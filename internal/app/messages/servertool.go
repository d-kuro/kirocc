package messages

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"net/http"
	"slices"

	"github.com/d-kuro/kirocc/internal/advisor"
	"github.com/d-kuro/kirocc/internal/anthropic"
	"github.com/d-kuro/kirocc/internal/auth"
	"github.com/d-kuro/kirocc/internal/httpx"
	"github.com/d-kuro/kirocc/internal/kiroproto"
	"github.com/d-kuro/kirocc/internal/logging"
	"github.com/d-kuro/kirocc/internal/models"
	"github.com/d-kuro/kirocc/internal/reqconv"
	"github.com/d-kuro/kirocc/internal/respconv"
	"github.com/d-kuro/kirocc/internal/toolsearch"
	"github.com/d-kuro/kirocc/internal/websearch"
	"github.com/google/uuid"
)

const maxToolSearchRounds = 3

// maxServerToolRounds caps the combined inner loop across all server-side
// tools (tool search + advisor + web search) so a pathological executor cannot
// ping-pong between them indefinitely.
const maxServerToolRounds = 6

// roundTotals accumulates per-round usage across tool-search rounds and folds
// in the current (partial) round when a final summary is needed.
type roundTotals struct {
	inputTokens  int
	outputTokens int
	credits      float64
	hasCredits   bool
}

// addCompleted accumulates a round whose accumulator is about to be reset.
func (t *roundTotals) addCompleted(in, out int, credits float64, hasCredits bool) {
	t.inputTokens += in
	t.outputTokens += out
	if hasCredits {
		t.credits += credits
		t.hasCredits = true
	}
}

// withCurrent returns the totals folded together with the current round's stats.
func (t roundTotals) withCurrent(in, out int, credits float64, hasCredits bool) (totalIn, totalOut int, totalCredits float64, totalHasCredits bool) {
	totalIn = t.inputTokens + in
	totalOut = t.outputTokens + out
	totalCredits = t.credits + credits
	totalHasCredits = t.hasCredits || hasCredits
	return
}

// creditsWith returns cumulative credits including the current round; the bool
// is true if any meteringEvent was observed across all rounds so far.
func (t roundTotals) creditsWith(credits float64, hasCredits bool) (float64, bool) {
	return t.credits + credits, t.hasCredits || hasCredits
}

// serverToolOrchestrator manages the inner loop for server-side tools (tool
// search, advisor and web search). Any context may be nil; at least one is set.
type serverToolOrchestrator struct {
	service           *Service
	tsCtx             *toolsearch.Context
	advCtx            *advisor.Context
	wsCtx             *websearch.Context
	req               *anthropic.Request
	creds             *auth.Credentials
	buildOpts         reqconv.BuildOptions
	contextWindowSize int
	responseModel     string
	// dropNames are the synthetic Kiro tool names this orchestrator intercepts.
	// Fixed once at construction: the active contexts never change afterwards.
	dropNames []string
}

// dropToolNames returns the synthetic Kiro tool names the orchestrator
// intercepts; they must never be recorded as client-visible tool calls.
// Fixed for the orchestrator's lifetime, so it is computed once in
// newServerToolOrchestrator.
func (o *serverToolOrchestrator) dropToolNames() []string {
	return o.dropNames
}

// intercepts reports whether a Kiro tool_use with this name belongs to the
// orchestrator rather than the client. Reads the same list the accumulator
// filters on, so the two views of "which tools are ours" cannot diverge.
func (o *serverToolOrchestrator) intercepts(toolName string) bool {
	return slices.Contains(o.dropNames, toolName)
}

// newServerToolUseID mints a client-visible server_tool_use block ID.
func newServerToolUseID() string {
	return "srvtoolu_" + uuid.New().String()[:24]
}

// maxRounds returns the inner-loop round cap: the historical tool-search cap
// when only tool search is active, the combined cap once another server-side
// tool can also consume rounds.
func (o *serverToolOrchestrator) maxRounds() int {
	if o.advCtx != nil || o.wsCtx != nil {
		return maxServerToolRounds
	}
	return maxToolSearchRounds
}

// run dispatches to the streaming or non-streaming implementation based on
// req.Stream. Returns retryReasonEmptyVisibleEndTurn when the upstream
// produced thinking-only output and the call site should retry.
func (o *serverToolOrchestrator) run(ctx context.Context, w http.ResponseWriter, session *streamSession) string {
	if o.req.Stream {
		return o.handleStreaming(ctx, session)
	}
	return o.handleNonStreaming(ctx, w)
}

func (o *serverToolOrchestrator) handleStreaming(ctx context.Context, session *streamSession) string {
	_, short := logging.TraceIDs(ctx)

	limit := o.req.OutputLimit()
	sw := respconv.NewSSEWriter(ctx, session, o.responseModel, o.contextWindowSize, o.req.StopSequences, localMaxTokens(o.buildOpts.ModelID, limit), 0)
	sw.OnVisibleOutput = session.Promote
	sw.SetDrainOnStop(models.IsReasoningModel(o.buildOpts.ModelID))
	// Loop-invariant: ResetAccumulator preserves the drop set across rounds.
	sw.SetDropToolNames(o.dropToolNames()...)

	msgs := slices.Clone(o.req.Messages)

	var totals roundTotals
	// endTurn is set when a round must be the last one (client tool calls were
	// emitted alongside an intercepted server tool, or max_tokens is used up);
	// distinguishes a normal close from hitting the round cap.
	var endTurn bool

	for round := range o.maxRounds() {
		payload, nameMap, err := o.buildPayload(msgs, limit)
		if err != nil {
			slog.WarnContext(ctx, "tool search payload build error", "trace_id", short, "err", err)
			final := newStreamFinalError(http.StatusBadRequest, errTypeInvalidRequest, err.Error())
			_ = session.WriteFinalError(final, func() error {
				return sw.WriteError(errTypeInvalidRequest, err.Error())
			})
			return ""
		}
		sw.SetToolNameMap(nameMap.ReverseMap())

		apiResp, err := o.service.client.GenerateAssistantResponse(ctx, o.creds.AccessToken, payload, o.creds.Region)
		if err != nil {
			logUpstreamError(ctx, short, err, "round", round+1)
			final := upstreamCallError(err, o.req.Model, payload)
			_ = session.WriteFinalError(final, func() error {
				return sw.WriteError(final.sseType, final.sseMessage)
			})
			return ""
		}
		session.Start()

		if round > 0 {
			// Accumulate usage from previous round before resetting.
			in, out := sw.Usage()
			credits, hasCredits := sw.Credits()
			totals.addCompleted(in, out, credits, hasCredits)
			sw.ResetAccumulator(o.contextWindowSize, o.req.StopSequences, localMaxTokens(o.buildOpts.ModelID, limit), 0)
		}

		var calls []respconv.ToolCall
		var streamErr, localStop bool
		var invalidReason string
		var isException bool
		var upstreamMessage string

		err = kiroproto.ParseStream(ctx, apiResp.Body, func(e kiroproto.Event) bool {
			if streamErr || localStop {
				return true
			}
			// After a server-tool frame is observed, keep parsing so subsequent
			// meteringEvent / contextUsageEvent frames flow into the accumulator.
			// Upstream errors in the tail must still abort the round.
			if len(calls) > 0 {
				if e.Type == kiroproto.EventException || e.Type == kiroproto.EventInvalidState {
					isException = e.Type == kiroproto.EventException
					invalidReason = e.InvalidStateReason
					upstreamMessage = e.ErrorText()
					streamErr = true
					return true
				}
				// Kiro can emit further tool calls after the intercepted one.
				// Client tool calls flow through HandleEvent so their tool_use
				// blocks are emitted, not lost.
				if e.Type == kiroproto.EventToolUse {
					if e.ToolStop && o.intercepts(e.ToolName) {
						calls = append(calls, respconv.ToolCall{ID: e.ToolUseID, Name: e.ToolName, Input: e.ToolInput})
						return false
					}
					if sw.HandleEvent(e) {
						localStop = sw.LocalStop()
						streamErr = !localStop
						return true
					}
					return false
				}
				sw.RecordTail(e)
				return false
			}
			if sw.WriteErr() != nil || session.Err() != nil {
				streamErr = true
				return true
			}
			if e.Type == kiroproto.EventToolUse && e.ToolStop && o.intercepts(e.ToolName) {
				calls = append(calls, respconv.ToolCall{ID: e.ToolUseID, Name: e.ToolName, Input: e.ToolInput})
				return false
			}
			if e.Type == kiroproto.EventException || e.Type == kiroproto.EventInvalidState {
				isException = e.Type == kiroproto.EventException
				invalidReason = e.InvalidStateReason
				upstreamMessage = e.ErrorText()
			}
			shouldStop := sw.HandleEvent(e)
			if sw.WriteErr() != nil || session.Err() != nil {
				streamErr = true
				return true
			}
			if !shouldStop {
				return false
			}
			// Upstream error frames terminate as errors even when a local
			// stop is already latched (e.g. an exception arriving mid-drain
			// after a GPT tool-use max_tokens stop).
			if e.Type == kiroproto.EventException || e.Type == kiroproto.EventInvalidState {
				streamErr = true
				return true
			}
			if sw.LocalStop() {
				localStop = true
				return true
			}
			streamErr = true
			return true
		})
		_ = apiResp.Body.Close()

		if sw.WriteErr() != nil || session.Err() != nil || ctx.Err() != nil {
			return ""
		}

		// A parse error or upstream error frame in the tail must abort the
		// orchestrator even when the server-tool frame was already observed.
		if streamErr {
			classification := classifyUpstreamError(isException, invalidReason, upstreamMessage)
			_ = session.WriteFinalError(classification.final, func() error {
				return sw.WriteError(classification.final.sseType, classification.final.sseMessage)
			})
			return ""
		}
		if err != nil {
			slog.ErrorContext(ctx, "stream error", "trace_id", short, "round", round+1, "err", err)
			final := newStreamFinalError(http.StatusBadGateway, errTypeStreamError, "upstream stream error")
			_ = session.WriteFinalError(final, func() error {
				return sw.WriteError(errTypeStreamError, "upstream stream error")
			})
			return ""
		}

		if len(calls) > 0 {
			sw.FlushHeldContent()
		}
		// A round that stopped early closes the message even after a server-tool
		// call: running the tool and asking again would hide the stop reason.
		if len(calls) == 0 || sw.StoppedEarly() {
			// streamErr was already handled above; only success/localStop reach here.
			if !localStop {
				if err := sw.Finish(); err != nil {
					return ""
				}
			}
			// Detect empty visible end_turn (thinking-only response) and signal retry.
			if !localStop && sw.IsEmptyVisibleEndTurn() && !session.IsPromoted() {
				session.Discard()
				slog.WarnContext(ctx, "empty visible end_turn detected in server tool loop", "trace_id", short)
				if credits, ok := totals.creditsWith(sw.Credits()); ok {
					logAbortedAttemptCredits(ctx, short, credits, retryReasonEmptyVisibleEndTurn)
				}
				return retryReasonEmptyVisibleEndTurn
			}
			if !session.IsPromoted() {
				if err := session.Promote(); err != nil {
					return ""
				}
			}
			in, out := sw.Usage()
			credits, hasCredits := sw.Credits()
			totalIn, totalOut, totalCredits, totalHasCredits := totals.withCurrent(in, out, credits, hasCredits)
			logResponseStats(ctx, short, totalIn, totalOut, sw.HasContextUsage(), sw.ContextUsagePercentage(), o.contextWindowSize, totalCredits, totalHasCredits)
			return ""
		}

		msgs = o.answerServerTools(ctx, short, round, calls, msgs, nameMap, sw.ReasoningBlocks(), &totals, sw)
		if sw.WriteErr() != nil || session.Err() != nil {
			return ""
		}

		if sw.HasToolUse() {
			// The same turn carries client tool calls; their tool_use blocks
			// were emitted above and only the client can answer them. Close the
			// message — the server tool's result is already in the stream and
			// returns via history on the next turn.
			endTurn = true
			break
		}

		var ok bool
		_, out := sw.Usage()
		if limit, ok = o.outputLeft(totals.outputTokens + out); !ok {
			sw.StopAtMaxTokens()
			endTurn = true
			break
		}
	}

	if !endTurn {
		// Max rounds reached without normal completion.
		slog.WarnContext(ctx, "server tool max rounds reached", "trace_id", short, "max_rounds", o.maxRounds())
	}
	if err := sw.Finish(); err != nil {
		return ""
	}
	if !session.IsPromoted() {
		if err := session.Promote(); err != nil {
			return ""
		}
	}
	in, out := sw.Usage()
	credits, hasCredits := sw.Credits()
	totalIn, totalOut, totalCredits, totalHasCredits := totals.withCurrent(in, out, credits, hasCredits)
	logResponseStats(ctx, short, totalIn, totalOut, sw.HasContextUsage(), sw.ContextUsagePercentage(), o.contextWindowSize, totalCredits, totalHasCredits)
	return ""
}

func (o *serverToolOrchestrator) handleNonStreaming(ctx context.Context, w http.ResponseWriter) string {
	_, short := logging.TraceIDs(ctx)

	limit := o.req.OutputLimit()
	msgs := slices.Clone(o.req.Messages)

	var out contentCollector
	var totals roundTotals
	// finalResp is the last round's response; its content and usage are replaced
	// by the totals of all rounds before it is written.
	var finalResp map[string]any

	var normalExit bool
	dropNames := o.dropToolNames()

	for round := range o.maxRounds() {
		payload, nameMap, err := o.buildPayload(msgs, limit)
		if err != nil {
			httpx.WriteError(w, http.StatusBadRequest, errTypeInvalidRequest, err.Error())
			return ""
		}

		apiResp, err := o.service.client.GenerateAssistantResponse(ctx, o.creds.AccessToken, payload, o.creds.Region)
		if err != nil {
			logUpstreamError(ctx, short, err, "round", round+1)
			final := upstreamCallError(err, o.req.Model, payload)
			writeUpstreamCallError(w, final)
			return ""
		}

		acc := respconv.NewNonStreamingAccumulator(o.contextWindowSize, o.req.StopSequences, localMaxTokens(o.buildOpts.ModelID, limit), 0)
		acc.SetDropToolNames(dropNames...)
		acc.SetToolNameMap(nameMap.ReverseMap())

		var hasError bool
		var calls []respconv.ToolCall
		err = kiroproto.ParseStream(ctx, apiResp.Body, func(e kiroproto.Event) bool {
			d := acc.ProcessEvent(e)
			if d.IsError {
				hasError = true
				return true
			}
			// Detect the filtered server-tool tool_use via EventDelta; client
			// tool calls are recorded by the accumulator as usual and surface
			// through acc.HasToolUse().
			if d.ToolStop && o.intercepts(d.ToolName) {
				calls = append(calls, respconv.ToolCall{ID: d.ToolUseID, Name: d.ToolName, Input: d.ToolInput})
			}
			return false
		})
		_ = apiResp.Body.Close()

		// A parse error or upstream error frame aborts the round even when the
		// server-tool frame was already observed — mirroring the streaming
		// path, which never runs an intercepted tool after a tail error.
		if err != nil || hasError {
			httpx.WriteError(w, http.StatusBadGateway, errTypeAPI, "upstream error")
			return ""
		}

		resp, stats := acc.BuildResponse(o.responseModel)
		totals.addCompleted(stats.InputTokens, stats.OutputTokens, stats.Credits, stats.HasCredits)
		finalResp = resp

		// Extract content blocks (intercepted server tools won't appear here
		// since they're filtered).
		content, _ := resp["content"].([]any)
		out.blocks = append(out.blocks, content...)

		// See handleStreaming: a round that stopped early closes the message.
		if len(calls) == 0 || acc.StoppedEarly() {
			// Detect empty visible end_turn (thinking-only response) and signal
			// retry. A retry restarts the request, so a later round keeps the
			// server-tool results it already has.
			if round == 0 && acc.IsEmptyVisibleEndTurn() {
				slog.WarnContext(ctx, "empty visible end_turn detected in server tool loop", "trace_id", short)
				if totals.hasCredits {
					logAbortedAttemptCredits(ctx, short, totals.credits, retryReasonEmptyVisibleEndTurn)
				}
				return retryReasonEmptyVisibleEndTurn
			}
			normalExit = true
			break
		}

		msgs = o.answerServerTools(ctx, short, round, calls, msgs, nameMap, acc.ReasoningBlocks(), &totals, &out)

		if acc.HasToolUse() {
			// Client tool calls were recorded in this round's content and only
			// the client can answer them; close the message. The server tool's
			// result returns via history on the next turn.
			normalExit = true
			break
		}

		var ok bool
		if limit, ok = o.outputLeft(totals.outputTokens); !ok {
			finalResp["stop_reason"] = anthropic.StopReasonMaxTokens
			normalExit = true
			break
		}
	}

	// Max rounds reached without normal completion.
	if !normalExit {
		slog.WarnContext(ctx, "server tool max rounds reached", "trace_id", short, "max_rounds", o.maxRounds())
	}

	// Build final response.
	usage := map[string]any{
		"input_tokens":                totals.inputTokens,
		"output_tokens":               totals.outputTokens,
		"cache_read_input_tokens":     0,
		"cache_creation_input_tokens": 0,
	}
	if iters := respconv.IterationMaps(out.iterations); iters != nil {
		usage["iterations"] = iters
	}
	finalResp["content"] = out.blocks
	finalResp["usage"] = usage

	w.Header().Set("Content-Type", "application/json")
	if err := json.MarshalWrite(w, finalResp); err != nil {
		slog.ErrorContext(ctx, "write non-streaming response failed", "err", err)
	}
	_, _ = w.Write([]byte("\n"))

	logResponseStats(ctx, short, totals.inputTokens, totals.outputTokens, false, 0, o.contextWindowSize, totals.credits, totals.hasCredits)
	return ""
}

// outputLeft returns the output limit of the next round: what used output tokens
// leave of the client's max_tokens, or 0 without a limit. ok is false when nothing
// is left.
func (o *serverToolOrchestrator) outputLeft(used int) (limit int, ok bool) {
	limit = o.req.OutputLimit()
	if limit == 0 {
		return 0, true
	}
	return limit - used, used < limit
}

// serverToolOutput receives what the client sees of the server tools: each call
// before the tool runs and its result after.
type serverToolOutput interface {
	WriteServerToolUse(id, name string, input map[string]any)
	WriteServerToolResult(block map[string]any)
	AddAdvisorIteration(iteration respconv.AdvisorIteration)
}

// contentCollector is the serverToolOutput of a non-streaming response.
type contentCollector struct {
	blocks     []any
	iterations []respconv.AdvisorIteration
}

func (c *contentCollector) WriteServerToolUse(id, name string, input map[string]any) {
	c.blocks = append(c.blocks, respconv.ServerToolUseBlock(id, name, input))
}

func (c *contentCollector) WriteServerToolResult(block map[string]any) {
	c.blocks = append(c.blocks, block)
}

func (c *contentCollector) AddAdvisorIteration(iteration respconv.AdvisorIteration) {
	c.iterations = append(c.iterations, iteration)
}

// serverToolAnswer is what the executor sees of one answered call in the next
// round.
type serverToolAnswer struct {
	input   map[string]any
	text    string
	isError bool
}

// answerServerTools runs the server tool calls of one round in order and returns
// the conversation with the round appended: an assistant message with the calls
// and a user message with their results. reasoning carries the round's thinking or
// redacted_thinking blocks, so the executor continues its own reasoning.
func (o *serverToolOrchestrator) answerServerTools(ctx context.Context, short string, round int, calls []respconv.ToolCall, msgs []anthropic.Message, nameMap *reqconv.ToolNameMap, reasoning []anthropic.ContentBlock, totals *roundTotals, out serverToolOutput) []anthropic.Message {
	uses := slices.Clone(reasoning)
	var results []anthropic.ContentBlock
	for _, call := range respconv.DeduplicateToolCalls(calls) {
		id := newServerToolUseID()
		var answer serverToolAnswer
		switch call.Name {
		case websearch.KiroToolName:
			answer = o.answerWebSearch(ctx, short, round, id, call.Input, out)
		case advisor.KiroToolName:
			answer = o.answerAdvisor(ctx, short, round, id, msgs, totals, out)
		default:
			answer = o.answerToolSearch(ctx, short, round, id, call.Input, nameMap, out)
		}
		uses = append(uses, anthropic.ContentBlock{Type: anthropic.BlockTypeServerToolUse, ID: id, Name: call.Name, Input: answer.input})
		results = append(results, anthropic.ContentBlock{
			Type: anthropic.BlockTypeToolResult, ToolUseID: id, Content: anthropic.MessageContent{Text: answer.text}, IsError: answer.isError,
		})
	}
	return append(msgs,
		anthropic.Message{Role: "assistant", Content: anthropic.MessageContent{Blocks: uses}},
		anthropic.Message{Role: "user", Content: anthropic.MessageContent{Blocks: results}},
	)
}

// webSearchOutcome is the result of one web search. Exactly one of errorCode
// or results is meaningful: a non-empty errorCode means the search failed and
// must surface as web_search_tool_result_error.
type webSearchOutcome struct {
	errorCode string
	results   []websearch.Result
}

// executeWebSearch performs one search: preflight checks, use accounting, then
// the provider call. A failure never aborts the client request — it comes back
// as an error code the executor can read and route around, which is how the
// real API reports a failed search.
func (o *serverToolOrchestrator) executeWebSearch(ctx context.Context, short string, round int, query string) webSearchOutcome {
	if o.wsCtx.PreflightError != "" {
		return webSearchOutcome{errorCode: o.wsCtx.PreflightError}
	}
	if !o.wsCtx.Consume() {
		slog.InfoContext(ctx, "web search max uses exceeded",
			"trace_id", short, "round", round+1, "max_uses", o.wsCtx.MaxUses)
		return webSearchOutcome{errorCode: anthropic.WebSearchErrorMaxUsesExceeded}
	}
	results, err := o.wsCtx.Search(ctx, query)
	if err != nil {
		code := websearch.ErrorCode(err)
		slog.WarnContext(ctx, "web search failed",
			"trace_id", short, "round", round+1,
			"provider", o.wsCtx.ProviderName(), "error_code", code, "err", err)
		return webSearchOutcome{errorCode: code}
	}
	slog.InfoContext(ctx, "web search executed",
		"trace_id", short, "round", round+1,
		"provider", o.wsCtx.ProviderName(), "query", query, "results", len(results),
	)
	return webSearchOutcome{results: results}
}

// answerWebSearch runs the search of one call.
func (o *serverToolOrchestrator) answerWebSearch(ctx context.Context, short string, round int, id, rawInput string, out serverToolOutput) serverToolAnswer {
	query, parseErr := parseWebSearchInput(rawInput)
	input := map[string]any{"query": query}
	out.WriteServerToolUse(id, o.wsCtx.ToolName, input)

	// A malformed input is the executor's mistake, not the client's, so it comes
	// back as invalid_tool_input rather than failing the request — the model can
	// then call the tool again correctly.
	outcome := webSearchOutcome{errorCode: anthropic.WebSearchErrorInvalidToolInput}
	if parseErr == nil {
		outcome = o.executeWebSearch(ctx, short, round, query)
	} else {
		slog.WarnContext(ctx, "web search input parse error", "trace_id", short, "err", parseErr)
	}

	if outcome.errorCode != "" {
		out.WriteServerToolResult(respconv.WebSearchErrorBlock(id, outcome.errorCode))
		// Errors reuse the shared renderer so live and replayed failures read
		// identically.
		return serverToolAnswer{input: input, isError: true, text: reqconv.ServerToolResultText(anthropic.ContentBlock{
			Type: anthropic.BlockTypeWebSearchToolResult,
			Content: anthropic.MessageContent{Blocks: []anthropic.ContentBlock{{
				Type:      anthropic.BlockTypeWebSearchResultError,
				ErrorCode: outcome.errorCode,
			}}},
		})}
	}
	out.WriteServerToolResult(respconv.WebSearchResultBlock(id, outcome.results))
	// The text carries each result's snippet — the excerpt is why results are
	// looped back at all; a title-and-URL list would make the model answer blind.
	// A round replayed from client history renders title and URL only
	// (reqconv.ServerToolResultText), so the two paths differ on success.
	return serverToolAnswer{input: input, text: websearch.LiveResultText(outcome.results)}
}

// parseWebSearchInput extracts the query from the web search tool input JSON.
func parseWebSearchInput(input string) (string, error) {
	var parsed struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal([]byte(input), &parsed); err != nil {
		return "", fmt.Errorf("parse web_search input: %w", err)
	}
	if parsed.Query == "" {
		return "", fmt.Errorf("parse web_search input: empty query")
	}
	return parsed.Query, nil
}

// answerToolSearch runs the tool search of one call and promotes the tools it
// finds. The result text is rendered by reqconv.ServerToolResultText, the same
// function that renders this round when it is replayed from client-supplied
// history, so the executor sees identical text either way. Tool names are
// shortened via nameMap so Kiro sees names matching the tool schema.
func (o *serverToolOrchestrator) answerToolSearch(ctx context.Context, short string, round int, id, rawInput string, nameMap *reqconv.ToolNameMap, out serverToolOutput) serverToolAnswer {
	query, maxResults, err := parseToolSearchInput(rawInput)
	input := map[string]any{"query": query}
	if maxResults > 0 {
		input["max_results"] = maxResults
	}
	out.WriteServerToolUse(id, o.tsCtx.SearchToolName, input)

	var results []string
	if err == nil {
		results, err = toolsearch.Search(query, o.tsCtx.DeferredTools, o.tsCtx.SearchType, maxResults)
	}
	slog.InfoContext(ctx, "tool search executed",
		"trace_id", short, "round", round+1, "query", query, "results", results, "err", err,
	)

	var inner anthropic.ContentBlock
	if err != nil {
		code := toolsearch.ErrorCode(err)
		out.WriteServerToolResult(respconv.ToolSearchErrorBlock(id, code))
		inner = anthropic.ContentBlock{Type: anthropic.BlockTypeToolSearchResultError, ErrorCode: code}
	} else {
		o.tsCtx.PromoteTools(results)
		out.WriteServerToolResult(respconv.ToolSearchResultBlock(id, results))
		inner = anthropic.ContentBlock{Type: anthropic.BlockTypeToolSearchSearchResult}
		for _, name := range results {
			inner.ToolReferences = append(inner.ToolReferences, anthropic.ContentBlock{
				Type:     anthropic.BlockTypeToolReference,
				ToolName: nameMap.Shorten(name),
			})
		}
	}
	return serverToolAnswer{input: input, isError: err != nil, text: reqconv.ServerToolResultText(anthropic.ContentBlock{
		Type:    anthropic.BlockTypeToolSearchToolResult,
		Content: anthropic.MessageContent{Blocks: []anthropic.ContentBlock{inner}},
	})}
}

// buildPayload builds the payload of the next round. limit is its output limit,
// or 0.
func (o *serverToolOrchestrator) buildPayload(msgs []anthropic.Message, limit int) (*kiroproto.Payload, *reqconv.ToolNameMap, error) {
	tmpReq := *o.req
	tmpReq.Messages = msgs
	opts := o.buildOpts
	opts.MaxTokens = models.ResolveMaxTokens(opts.ModelID, limit)
	return reqconv.BuildPayload(&tmpReq, opts)
}

// parseToolSearchInput extracts query and max_results from the ToolSearch tool input JSON.
// Input the model got wrong is an ErrInvalidPattern.
func parseToolSearchInput(input string) (query string, maxResults int, err error) {
	var parsed struct {
		Query      string  `json:"query"`
		MaxResults float64 `json:"max_results"`
	}
	if uerr := json.Unmarshal([]byte(input), &parsed); uerr != nil {
		return "", 0, fmt.Errorf("parse tool_search input: %w: %v", toolsearch.ErrInvalidPattern, uerr)
	}
	return parsed.Query, int(parsed.MaxResults), nil
}
