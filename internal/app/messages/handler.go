package messages

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/d-kuro/kirocc/internal/advisor"
	"github.com/d-kuro/kirocc/internal/anthropic"
	"github.com/d-kuro/kirocc/internal/auth"
	"github.com/d-kuro/kirocc/internal/httpx"
	"github.com/d-kuro/kirocc/internal/logging"
	"github.com/d-kuro/kirocc/internal/models"
	"github.com/d-kuro/kirocc/internal/reqconv"
	"github.com/d-kuro/kirocc/internal/toolsearch"
	"github.com/d-kuro/kirocc/internal/websearch"
	"github.com/google/uuid"
)

const headerCCSessionID = "X-Claude-Code-Session-Id"

func (s *Service) HandleMessages(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	traceID, short := logging.TraceIDs(ctx)

	req, err := parseAndValidateRequest(ctx, w, r, s.maxRequestBody)
	if err != nil {
		// A body over the cap is actionable in a way a malformed body is not
		// (drop images, /compact, or raise -max-request-body), and the decoder
		// error alone does not say which it was. Report the size and the cap.
		if errors.As(err, new(*http.MaxBytesError)) {
			slog.WarnContext(ctx, "request body too large",
				"trace_id", short, "limit_bytes", s.maxRequestBody, "content_length", r.ContentLength)
			httpx.WriteError(w, http.StatusRequestEntityTooLarge, errTypeInvalidRequest,
				fmt.Sprintf("request body exceeds the %d byte limit; raise -max-request-body (or KIROCC_MAX_REQUEST_BODY) to allow larger requests", s.maxRequestBody))
			return
		}
		slog.WarnContext(ctx, "invalid request", "trace_id", short, "err", err)
		httpx.WriteError(w, http.StatusBadRequest, errTypeInvalidRequest, err.Error())
		return
	}

	// The Anthropic API takes 0 to fill the prompt cache without a reply. Kiro
	// always replies, and its minimum is above 0. count_tokens ignores the field,
	// so parseAndValidateRequest does not check it.
	if req.MaxTokens != nil && *req.MaxTokens < 1 {
		slog.WarnContext(ctx, "invalid max_tokens", "trace_id", short, "max_tokens", *req.MaxTokens)
		httpx.WriteError(w, http.StatusBadRequest, errTypeInvalidRequest,
			"max_tokens: must be at least 1. Kiro always generates a reply, so cache pre-warming with 0 is not supported")
		return
	}

	// The header carries the Claude Code session ID, used as the Kiro
	// conversationId. Honour it when present, but it is optional: clients that
	// hit /v1/messages directly (model probes, non-Claude-Code callers) have no
	// session, so fall back to a per-request UUID rather than reject them.
	ccSessionID := r.Header.Get(headerCCSessionID)
	if ccSessionID == "" {
		ccSessionID = uuid.NewString()
		slog.DebugContext(ctx, "no "+headerCCSessionID+" header; using generated conversation id",
			"trace_id", short, "conversation_id", ccSessionID)
	}
	ctx = logging.WithSessionID(ctx, ccSessionID)
	r = r.WithContext(ctx)

	slog.DebugContext(ctx, "client request headers",
		"trace_id", traceID,
		"session_id", ccSessionID,
		"headers", logging.SafeHeaders{H: r.Header},
	)

	creds, err := s.auth.GetToken(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "auth error", "trace_id", short, "err", err)
		httpx.WriteError(w, http.StatusUnauthorized, ErrTypeAuthentication, "authentication failed")
		return
	}

	kiroModel, suffixThinking, contextWindowSize, anthropicModel := models.Resolve(req.Model, anthropic.HasContext1MBeta(r.Header))
	opts := s.buildOptions(ctx, req, kiroModel, creds.ProfileARN, ccSessionID, suffixThinking)

	logRequest(ctx, short, opts, contextWindowSize, req.Stream)

	// Server-side tools (tool search, advisor, web search) short-circuit to the
	// orchestrator, which has its own retry loop.
	tsCtx, advCtx, wsCtx := opts.ToolSearchCtx, opts.AdvisorCtx, opts.WebSearchCtx
	// A web_search definition with no provider configured cannot be honoured:
	// Kiro has no web search, and forwarding the definition as a callable tool
	// returns a tool_use block the client discards — the search silently
	// reports no results. Refusing says so instead.
	if wsCtx == nil && anthropic.FindWebSearchTool(req.Tools) != nil {
		slog.WarnContext(ctx, "web search requested but no provider is configured", "trace_id", short)
		httpx.WriteError(w, http.StatusBadRequest, errTypeInvalidRequest,
			"web_search_20250305 is not supported: Kiro has no web search capability. "+
				"Start kirocc with -web-search-provider to run searches in-proxy, "+
				"or take the tool out of the request (claude --disallowedTools WebSearch).")
		return
	}
	if wsCtx != nil {
		slog.InfoContext(ctx, "web search enabled",
			"trace_id", short,
			"provider", wsCtx.ProviderName(),
			"max_uses", wsCtx.MaxUses,
		)
	}
	if tsCtx != nil {
		slog.InfoContext(ctx, "tool search enabled",
			"trace_id", short,
			"search_type", tsCtx.SearchType,
			"deferred_tools", len(tsCtx.DeferredTools),
			"active_tools", len(tsCtx.ActiveTools),
		)
	}
	if tsCtx != nil || advCtx != nil || wsCtx != nil {
		s.runServerTools(ctx, w, req, creds, opts, anthropicModel, contextWindowSize, short)
		return
	}

	payload, nameMap, err := reqconv.BuildPayload(req, opts)
	if err != nil {
		slog.WarnContext(ctx, "payload build error", "trace_id", short, "err", err)
		httpx.WriteError(w, http.StatusBadRequest, errTypeInvalidRequest, err.Error())
		return
	}

	s.executeWithRetry(ctx, w, &invocation{
		req:               req,
		payload:           payload,
		creds:             creds,
		model:             kiroModel,
		responseModel:     anthropicModel,
		contextWindowSize: contextWindowSize,
		toolNameMap:       nameMap.ReverseMap(),
	})
}

// logRequest emits the "--> POST /v1/messages" info log summarizing the call.
// Thinking and effort are logged as sent; "default" means the field is omitted
// and the backend decides.
func logRequest(ctx context.Context, short string, opts reqconv.BuildOptions, contextWindowSize int, stream bool) {
	thinking := "default"
	if opts.Thinking != nil {
		thinking = opts.Thinking.Type
	}
	slog.InfoContext(ctx, "--> POST /v1/messages",
		"trace_id", short,
		"session_id", logging.ShortID(opts.ConversationID),
		"model", opts.ModelID,
		"thinking", thinking,
		"effort", cmp.Or(opts.Effort, "default"),
		"stream", stream,
		"context_window", formatContextWindow(contextWindowSize),
	)
}

// buildOptions resolves everything the payload depends on besides the request
// itself. Both the live send path and count_tokens call this so the payload
// they build is identical — a token count derived from a different tool list
// would under-report by the size of the tool schemas.
func (s *Service) buildOptions(ctx context.Context, req *anthropic.Request, kiroModel, profileARN, conversationID string, suffixThinking bool) reqconv.BuildOptions {
	tsCtx := toolsearch.NewContext(req.Tools)
	if tsCtx != nil {
		tsCtx.PromoteTools(reqconv.ExtractToolReferences(req.Messages))
	}
	return reqconv.BuildOptions{
		ProfileARN:     profileARN,
		ModelID:        kiroModel,
		ConversationID: conversationID,
		Effort:         resolveEffort(ctx, kiroModel, req),
		Thinking:       resolveThinking(ctx, kiroModel, req, suffixThinking),
		MaxTokens:      models.ResolveMaxTokens(kiroModel, req.OutputLimit()),
		ToolSearchCtx:  tsCtx,
		// models.ResolveKnown is strict by design: an unknown advisor model must
		// yield model_not_found, never a silent downgrade to a default model.
		AdvisorCtx:   advisor.NewContext(req.Tools, models.ResolveKnown),
		WebSearchCtx: websearch.NewContext(req.Tools, s.webSearch, s.webSearchMaxResults),
	}
}

// runServerTools wires up the orchestrator and retries once on empty-visible end_turn.
func (s *Service) runServerTools(ctx context.Context, w http.ResponseWriter, req *anthropic.Request, creds *auth.Credentials, opts reqconv.BuildOptions, responseModel string, contextWindowSize int, short string) {
	var toolNames []string
	if opts.ToolSearchCtx != nil {
		toolNames = append(toolNames, toolsearch.KiroToolSearchName)
	}
	if opts.AdvisorCtx != nil {
		toolNames = append(toolNames, advisor.KiroToolName)
	}
	if opts.WebSearchCtx != nil {
		toolNames = append(toolNames, websearch.KiroToolName)
	}
	orch := &serverToolOrchestrator{
		service:           s,
		tsCtx:             opts.ToolSearchCtx,
		advCtx:            opts.AdvisorCtx,
		wsCtx:             opts.WebSearchCtx,
		req:               req,
		creds:             creds,
		buildOpts:         opts,
		contextWindowSize: contextWindowSize,
		responseModel:     responseModel,
		toolNames:         toolNames,
	}
	if req.Stream {
		session := newStreamSession(ctx, w, s.keepAliveInterval)
		defer session.Stop()
		s.runServerToolsWithRetry(session.Context(), session, session, orch, short)
		return
	}
	s.runServerToolsWithRetry(ctx, w, nil, orch, short)
}

func (s *Service) runServerToolsWithRetry(ctx context.Context, w http.ResponseWriter, session *streamSession, orch *serverToolOrchestrator, short string) {
	reason := orch.run(ctx, w, session)
	if reason != retryReasonEmptyVisibleEndTurn {
		return
	}
	slog.WarnContext(ctx, "retrying server tool loop after empty visible end_turn", "trace_id", short)
	if r2 := orch.run(ctx, w, session); r2 == retryReasonEmptyVisibleEndTurn {
		slog.ErrorContext(ctx, "server tool retry also returned empty visible end_turn", "trace_id", short)
		if session != nil {
			_ = session.WriteFinalError(newStreamFinalError(http.StatusBadGateway, errTypeAPI, "upstream returned empty response"), nil)
		} else {
			httpx.WriteError(w, http.StatusBadGateway, errTypeAPI, "upstream returned empty response")
		}
	}
}
