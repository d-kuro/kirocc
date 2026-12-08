package messages

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/d-kuro/kirocc/internal/anthropic"
	"github.com/d-kuro/kirocc/internal/auth"
	"github.com/d-kuro/kirocc/internal/httpx"
	"github.com/d-kuro/kirocc/internal/kiroproto"
	"github.com/d-kuro/kirocc/internal/logging"
)

// invocation bundles everything callAndHandle needs for one upstream attempt.
// Replaces the former 11-argument callAndHandle signature.
type invocation struct {
	req               *anthropic.Request
	payload           *kiroproto.Payload
	creds             *auth.Credentials
	model             string
	responseModel     string
	contextWindowSize int
	thinking          bool
	toolNameMap       map[string]string
}

// callAndHandle performs one upstream call for the invocation and streams or
// buffers the response to w. Returns a non-empty retry reason if the request
// failed before semantic output was promoted (transport keep-alives do not
// prevent that transparent retry); returns "" once a reply or a final error
// was written.
func (s *Service) callAndHandle(ctx context.Context, w http.ResponseWriter, session *streamSession, inv *invocation, attempt int) string {
	_, short := logging.TraceIDs(ctx)
	capture := newUpstreamAttemptCapture(ctx, s.captureEnabled, inv.payload, inv.model, inv.thinking, inv.req.Stream, attempt)

	apiResp, err := s.client.GenerateAssistantResponse(ctx, inv.creds.AccessToken, inv.payload, inv.creds.Region)
	if err != nil {
		logUpstreamError(ctx, short, err)
		if session != nil {
			_ = session.WriteFinalError(newStreamFinalError(http.StatusBadGateway, errTypeAPI, "upstream API error"), nil)
		} else {
			httpx.WriteError(w, http.StatusBadGateway, errTypeAPI, "upstream API error")
		}
		return ""
	}
	body := apiResp.Body
	defer func() { _ = body.Close() }()
	if capture != nil {
		capture.setResponseHeaders(apiResp.Header)
	}

	emptyDiag := []any{"attempt", attempt, "model", inv.model, "effort", effortOf(inv.payload)}
	var reason string
	if inv.req.Stream {
		reason = s.handleStreamingResponse(ctx, session, apiResp, inv.model, inv.responseModel, inv.contextWindowSize, inv.req.StopSequences, inv.req.MaxTokens, apiResp.PromptTokens, capture, inv.toolNameMap, emptyDiag)
	} else {
		reason = s.handleNonStreamingResponse(ctx, w, apiResp, inv.responseModel, inv.contextWindowSize, inv.req.StopSequences, inv.req.MaxTokens, apiResp.PromptTokens, capture, inv.toolNameMap, emptyDiag)
	}
	if reason == retryReasonEmptyVisibleEndTurn {
		capture.logCapture(ctx, reason)
	}
	return reason
}

// executeWithRetry runs the invocation and retries it once on a retryable
// reason: an empty visible end_turn (handled by the configured emptyRetry
// policy) or a retryable invalidStateEvent (retried at once on a fresh
// conversation ID). Terminal error responses are written to w.
func (s *Service) executeWithRetry(ctx context.Context, w http.ResponseWriter, inv *invocation) {
	if inv.req.Stream {
		session := newStreamSession(ctx, w, s.keepAliveInterval)
		defer session.Stop()
		s.executeRetry(session.Context(), session, session, inv)
		return
	}
	s.executeRetry(ctx, w, nil, inv)
}

func (s *Service) executeRetry(ctx context.Context, w http.ResponseWriter, session *streamSession, inv *invocation) {
	_, short := logging.TraceIDs(ctx)

	reason := s.callAndHandle(ctx, w, session, inv, 1)
	if reason == "" {
		return
	}

	slog.WarnContext(ctx, "retrying upstream request",
		"trace_id", short,
		"reason", reason,
	)
	isEmptyRetry := reason == retryReasonEmptyVisibleEndTurn
	if isEmptyRetry {
		if err := s.emptyRetry.prepare(ctx, inv.payload); err != nil {
			s.emptyRetry.logOutcome(ctx, short, inv.model, effortOf(inv.payload), emptyRetryCanceled)
			return // client went away during the retry delay
		}
	} else {
		// Clear conversation ID to break out of a stuck state signaled by a
		// retryable invalidStateEvent like CONTENT_LENGTH_EXCEEDS_THRESHOLD.
		inv.payload.ConversationState.ConversationID = ""
	}

	var rec *statusRecorder
	if session == nil {
		rec = &statusRecorder{ResponseWriter: w}
		w = rec
	}
	reason2 := s.callAndHandle(ctx, w, session, inv, 2)
	if isEmptyRetry {
		failed := (session != nil && session.WroteFinalError()) || (rec != nil && rec.failed())
		s.emptyRetry.logOutcome(ctx, short, inv.model, effortOf(inv.payload), retryOutcome(ctx, reason2, failed))
	}
	if reason2 == "" {
		return
	}
	if reason2 == retryReasonEmptyVisibleEndTurn {
		slog.ErrorContext(ctx, "retry also returned empty visible end_turn",
			"trace_id", short, "reason", reason2)
		if session != nil {
			_ = session.WriteFinalError(newStreamFinalError(http.StatusBadGateway, errTypeAPI, "upstream returned empty response"), nil)
		} else {
			httpx.WriteError(w, http.StatusBadGateway, errTypeAPI, "upstream returned empty response")
		}
		return
	}
	// Retry ended with a different (final) error — report it as invalid state.
	slog.ErrorContext(ctx, "retry failed",
		"trace_id", short, "first_reason", reason, "second_reason", reason2)
	if session != nil {
		_ = session.WriteFinalError(newStreamFinalError(http.StatusBadRequest, errTypeInvalidRequest, "invalid state: "+reason2), nil)
	} else {
		httpx.WriteError(w, http.StatusBadRequest, errTypeInvalidRequest, "invalid state: "+reason2)
	}
}
