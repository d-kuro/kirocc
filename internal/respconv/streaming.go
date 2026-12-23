package respconv

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/d-kuro/kirocc/internal/anthropic"
	"github.com/d-kuro/kirocc/internal/kiroproto"
	"github.com/google/uuid"
)

// SSEWriter writes Anthropic-compatible SSE events to an http.ResponseWriter.
type SSEWriter struct {
	ctx        context.Context
	w          http.ResponseWriter
	flusher    http.Flusher
	model      string
	msgID      string
	blockIndex int
	activeType string // "thinking", "text", "tool_use", or ""
	started    bool
	writeErr   error
	acc        responseAccumulator

	// pendingRedacted holds redacted_thinking blobs that have arrived but are
	// not yet written downstream, so a blob that turns out to trail the whole
	// answer can be dropped instead of emitted. Kiro's `auto` router sends its
	// blob after the text block; Anthropic always puts reasoning first, and
	// Claude Code's final-result extraction keeps only text that follows the
	// last thinking block — so a trailing blob silently empties the result for
	// `claude -p` and the SDK. Flushed in arrival order ahead of the next
	// visible block, which leaves the GPT 5.6 ordering (blob with its tool
	// round) byte-identical.
	pendingRedacted []string
	// Prefix of pendingRedacted that arrived before the latest text event.
	// That event may be held by the tag/stop parser until Finish, so these
	// blobs must precede its text while later blobs can still be dropped.
	pendingRedactedBeforeText int

	// advisorIterations accumulates advisor consultation usage across rounds;
	// emitted as usage.iterations[] in the final message_delta.
	advisorIterations []AdvisorIteration

	// drainOnStop keeps the stream draining after an adapter-side stop when a
	// completed tool call exists, so a trailing reasoningContentEvent blob
	// (GPT 5.6) can still be captured. Set by the caller for models that emit
	// trailing reasoning; Claude models finish immediately to avoid paying for
	// tokens the client will never receive.
	drainOnStop bool

	// OnVisibleOutput is called once, just before the first visible output
	// (text delta or tool_use) is written. Used by the stream session to promote
	// the buffered writer to direct mode.
	OnVisibleOutput func() error
	visibleFired    bool
}

// NewSSEWriter creates a new SSEWriter and sets response headers.
func NewSSEWriter(ctx context.Context, w http.ResponseWriter, model string, contextWindowSize int, stopSequences []string, maxTokens int, preCountedInputTokens int) *SSEWriter {
	if setter, ok := w.(interface{ SetSSEHeaders() }); ok {
		setter.SetSSEHeaders()
	} else {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
	}

	f, _ := w.(http.Flusher)
	sw := &SSEWriter{
		ctx:        ctx,
		w:          w,
		flusher:    f,
		model:      model,
		msgID:      "msg_" + uuid.New().String()[:24],
		blockIndex: -1,
		acc:        newAccumulator(contextWindowSize, stopSequences, maxTokens, preCountedInputTokens),
	}
	return sw
}

// Started reports whether the SSE stream has been started (message_start sent).
func (s *SSEWriter) Started() bool {
	return s.started
}

// LocalStop reports whether the stream was stopped by adapter-side logic (stop_sequence / max_tokens).
func (s *SSEWriter) LocalStop() bool {
	return s.acc.LocalStop
}

// StopAtMaxTokens makes Finish report max_tokens. Call it when the finished
// rounds used up the limit and no further round can run.
func (s *SSEWriter) StopAtMaxTokens() {
	s.acc.StopReason = anthropic.StopReasonMaxTokens
}

// WriteErr returns the first downstream write, promotion, or flush error.
func (s *SSEWriter) WriteErr() error {
	return s.writeErr
}

// HandleEvent processes a single Kiro event and writes SSE events.
// Returns true if the stream should be terminated (error or adapter-side stop).
func (s *SSEWriter) HandleEvent(e kiroproto.Event) bool {
	d := s.acc.ProcessEvent(e)

	switch e.Type {
	case kiroproto.EventAssistantResponse:
		if d.HasAssistantContent {
			s.pendingRedactedBeforeText = len(s.pendingRedacted)
		}
		// Handle thinking delta from tag parsing.
		if d.ThinkingDelta != "" {
			s.writeThinkingDelta(d)
		}
		// Handle text delta.
		if d.TextDelta != "" {
			s.ensureStarted()
			s.fireVisibleOutput()
			s.switchBlock(anthropic.BlockTypeText)
			s.writeDelta("text_delta", "text", d.TextDelta)
		}
		if d.StopSignal {
			return s.stopOrDrain()
		}

	case kiroproto.EventReasoningContent:
		if d.RedactedContent != "" {
			s.ensureStarted()
			s.pendingRedacted = append(s.pendingRedacted, d.RedactedContent)
			if d.StopSignal {
				return s.stopOrDrain()
			}
			return false
		}
		if d.ThinkingDelta != "" {
			s.writeThinkingDelta(d)
		}
		if d.Signature != "" {
			s.writeSignatureDelta(d.Signature)
		}
		if d.StopSignal {
			return s.stopOrDrain()
		}

	case kiroproto.EventToolUse:
		s.writeHeldContent(d.TextDelta, d.ThinkingDelta)
		if !d.ToolStop {
			if d.StopSignal {
				return s.stopOrDrain()
			}
			return false
		}
		s.ensureStarted()
		s.fireVisibleOutput()
		s.flushPendingRedacted()
		s.closeActiveBlock()
		s.blockIndex++
		s.activeType = anthropic.BlockTypeToolUse
		s.writeSSE("content_block_start", map[string]any{
			"type":  "content_block_start",
			"index": s.blockIndex,
			"content_block": map[string]any{
				"type":  anthropic.BlockTypeToolUse,
				"id":    d.ToolUseID,
				"name":  d.ToolName,
				"input": map[string]any{},
			},
		})
		s.writeSSE("content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": s.blockIndex,
			"delta": map[string]any{
				"type":         "input_json_delta",
				"partial_json": d.ToolInput,
			},
		})
		if d.StopSignal {
			return s.stopOrDrain()
		}

	case kiroproto.EventInvalidState, kiroproto.EventException:
		// Error classification and JSON-vs-SSE output belong to the request-scoped
		// stream session, which knows whether HTTP is committed and whether
		// semantic output has been promoted.
		return true
	}
	return false
}

// WriteError writes an error SSE event to the stream.
func (s *SSEWriter) WriteError(errType, message string) error {
	s.closeActiveBlock()
	s.writeSSE("error", map[string]any{
		"type":  "error",
		"error": map[string]any{"type": errType, "message": message},
	})
	return s.writeErr
}

// Finish writes the closing SSE events (message_delta + message_stop).
func (s *SSEWriter) Finish() error {
	s.ensureStarted()

	textDelta, thinkingDelta, res := finalizeResult(&s.acc)
	// Decide which blobs trail the answer before switchBlock can flush them
	// ahead of text that was held for tag/stop matching. Keep any prefix that
	// preceded the held content, and keep every blob needed for tool replay.
	if s.acc.TextBuf.Len() > 0 && !s.acc.HasToolUse {
		keep := 0
		if textDelta != "" || thinkingDelta != "" {
			keep = s.pendingRedactedBeforeText
		}
		s.pendingRedacted = s.pendingRedacted[:keep]
	}
	s.writeHeldDeltas(textDelta, thinkingDelta)

	// Tool and reasoning-only rounds retain their blobs even without a next
	// text block to flush them. IsEmptyVisibleEndTurn still detects retries.
	s.flushPendingRedacted()

	s.closeActiveBlock()

	// Do NOT inject an empty text block here. If this is a thinking-only
	// response, the caller will detect it via IsEmptyVisibleEndTurn
	// and retry the request instead.

	if iters := IterationMaps(s.advisorIterations); iters != nil {
		res.Usage["iterations"] = iters
	}
	s.writeSSE("message_delta", map[string]any{
		"type": "message_delta",
		"delta": map[string]any{
			"stop_reason":   res.StopReason,
			"stop_sequence": res.StopSequence,
			"stop_details":  res.StopDetails,
		},
		"usage": res.Usage,
	})
	s.writeSSE("message_stop", map[string]any{
		"type": "message_stop",
	})
	return s.writeErr
}

// FlushHeldContent writes the text still held by the tag/stop parser. Call it
// once a server-tool call ends the round's text: the released text can itself
// reach a stop, which StoppedEarly then reports.
func (s *SSEWriter) FlushHeldContent() {
	s.writeHeldContent(s.acc.FinalizeStream())
}

// writeHeldContent writes content that the accumulator held for a partial
// <thinking> tag or stop-sequence prefix, ahead of the tool block that ends it.
// Blobs that arrived after the held content stay pending so the content keeps
// its place in the open block.
func (s *SSEWriter) writeHeldContent(textDelta, thinkingDelta string) {
	if textDelta == "" && thinkingDelta == "" {
		return
	}
	trailing := s.pendingRedacted[s.pendingRedactedBeforeText:]
	s.pendingRedacted = s.pendingRedacted[:s.pendingRedactedBeforeText]
	s.writeHeldDeltas(textDelta, thinkingDelta)
	s.pendingRedacted = trailing
}

func (s *SSEWriter) writeHeldDeltas(textDelta, thinkingDelta string) {
	if thinkingDelta != "" {
		s.writeThinkingDelta(EventDelta{ThinkingDelta: thinkingDelta})
	}
	if textDelta != "" {
		s.ensureStarted()
		s.fireVisibleOutput()
		s.switchBlock(anthropic.BlockTypeText)
		s.writeDelta("text_delta", "text", textDelta)
	}
}

func (s *SSEWriter) ensureStarted() {
	if s.started {
		return
	}
	s.started = true
	s.writeSSE("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id":            s.msgID,
			"type":          "message",
			"role":          "assistant",
			"content":       []any{},
			"model":         s.model,
			"stop_reason":   nil,
			"stop_sequence": nil,
			"usage":         s.acc.UsageMap(0, 0),
		},
	})
}

func (s *SSEWriter) switchBlock(blockType string) {
	s.flushPendingRedacted()
	if s.activeType == blockType {
		return
	}
	s.closeActiveBlock()
	s.blockIndex++
	s.activeType = blockType

	var contentBlock map[string]any
	switch blockType {
	case anthropic.BlockTypeThinking:
		contentBlock = map[string]any{
			"type":      anthropic.BlockTypeThinking,
			"thinking":  "",
			"signature": "",
		}
	case anthropic.BlockTypeText:
		contentBlock = map[string]any{
			"type": anthropic.BlockTypeText,
			"text": "",
		}
	}

	s.writeSSE("content_block_start", map[string]any{
		"type":          "content_block_start",
		"index":         s.blockIndex,
		"content_block": contentBlock,
	})
}

// flushPendingRedacted writes any deferred redacted_thinking blobs as their own
// content blocks, in arrival order, ahead of whatever block opens next. A blob
// that genuinely precedes text or a tool call therefore keeps the position it
// arrived in; only one left pending at Finish is reconsidered.
func (s *SSEWriter) flushPendingRedacted() {
	s.pendingRedactedBeforeText = 0
	if len(s.pendingRedacted) == 0 {
		return
	}
	blobs := s.pendingRedacted
	s.pendingRedacted = nil
	s.closeActiveBlock()
	for _, data := range blobs {
		s.blockIndex++
		s.writeSSE("content_block_start", map[string]any{
			"type":  "content_block_start",
			"index": s.blockIndex,
			"content_block": map[string]any{
				"type": anthropic.BlockTypeRedactedThinking,
				"data": data,
			},
		})
		s.writeRawSSE("content_block_stop", `{"type":"content_block_stop","index":%d}`, s.blockIndex)
	}
}

func (s *SSEWriter) closeActiveBlock() {
	if s.activeType == "" {
		return
	}
	s.writeRawSSE("content_block_stop", `{"type":"content_block_stop","index":%d}`, s.blockIndex)
	s.activeType = ""
}

// writeBlock emits the content_block_start → [content_block_delta] → content_block_stop
// sequence for a single self-contained block (tool_use, server_tool_use, tool_search results).
// closes any previously active block first. delta may be nil when no delta event is needed.
func (s *SSEWriter) writeBlock(contentBlock, delta map[string]any) {
	s.flushPendingRedacted()
	s.closeActiveBlock()
	s.blockIndex++
	s.writeSSE("content_block_start", map[string]any{
		"type":          "content_block_start",
		"index":         s.blockIndex,
		"content_block": contentBlock,
	})
	if delta != nil {
		s.writeSSE("content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": s.blockIndex,
			"delta": delta,
		})
	}
	s.writeRawSSE("content_block_stop", `{"type":"content_block_stop","index":%d}`, s.blockIndex)
}

// Usage returns the best available input and output token counts.
func (s *SSEWriter) Usage() (inputTokens, outputTokens int) {
	return s.acc.resolvedUsage()
}

// CacheReadInputTokens returns the cache read input token count.
func (s *SSEWriter) CacheReadInputTokens() int { return s.acc.CacheReadInputTokens }

// CacheWriteInputTokens returns the cache write input token count.
func (s *SSEWriter) CacheWriteInputTokens() int { return s.acc.CacheWriteInputTokens }

// ContextUsagePercentage returns the context usage percentage from Kiro, or 0 if not received.
func (s *SSEWriter) ContextUsagePercentage() float64 { return s.acc.ContextUsagePercentage }

// HasContextUsage reports whether a contextUsageEvent was received.
func (s *SSEWriter) HasContextUsage() bool { return s.acc.HasContextUsage }

// Credits returns the per-response credit consumption from meteringEvent.
// The bool is false if no meteringEvent was received.
func (s *SSEWriter) Credits() (float64, bool) { return s.acc.Credits, s.acc.HasCredits }

// RecordTail forwards trailing events to the inner accumulator without writing
// anything to the SSE stream. Used by the tool-search orchestrator to keep
// collecting the stop reason, credit/context usage and trailing redacted
// reasoning blobs after the upstream tool-use frame is detected, so cumulative
// stats stay accurate and the blob can be replayed into the next round's history.
// Text and thinking are dropped: the client never receives them.
func (s *SSEWriter) RecordTail(e kiroproto.Event) {
	switch e.Type {
	case kiroproto.EventAssistantResponse:
		return
	case kiroproto.EventReasoningContent:
		if e.RedactedContent == "" {
			return
		}
	}
	s.acc.ProcessEvent(e)
}

// ReasoningBlocks: see responseAccumulator.ReasoningBlocks.
func (s *SSEWriter) ReasoningBlocks() []anthropic.ContentBlock { return s.acc.ReasoningBlocks() }

// SetDrainOnStop marks the stream as draining after an adapter-side stop when
// a completed tool call exists. Set for models that emit a trailing
// reasoningContentEvent blob after tool_use (GPT 5.6).
func (s *SSEWriter) SetDrainOnStop(drain bool) {
	s.drainOnStop = drain
}

// stopOrDrain handles an adapter-side stop signal (stop_sequence / max_tokens).
// When drainOnStop is set and a completed tool call exists, the model may still
// deliver a trailing reasoningContentEvent blob the client needs for
// continuation, so the stream keeps draining; the caller's parse loop reaches
// upstream EOF and calls Finish. Otherwise the stream finishes immediately to
// avoid paying for tokens the client will never receive.
func (s *SSEWriter) stopOrDrain() bool {
	if s.drainOnStop && s.acc.HasToolUse {
		return false
	}
	_ = s.Finish()
	return true
}

// writeThinkingDelta writes a thinking_delta SSE event using direct formatting.
func (s *SSEWriter) writeThinkingDelta(d EventDelta) {
	s.ensureStarted()
	s.switchBlock(anthropic.BlockTypeThinking)
	s.writeDelta("thinking_delta", "thinking", d.ThinkingDelta)
}

// writeSignatureDelta signs the thinking block. Kiro sends the signature after
// the thinking text, or without any text when display is "omitted"; the latter
// opens a block with one empty thinking_delta, as the Anthropic API does.
func (s *SSEWriter) writeSignatureDelta(signature string) {
	if s.activeType != anthropic.BlockTypeThinking {
		s.writeThinkingDelta(EventDelta{})
	}
	s.writeDelta("signature_delta", "signature", signature)
}

// fireVisibleOutput calls OnVisibleOutput once when the first visible content
// (text or tool_use) is about to be written.
func (s *SSEWriter) fireVisibleOutput() {
	if s.visibleFired {
		return
	}
	s.visibleFired = true
	if s.OnVisibleOutput != nil {
		if err := s.OnVisibleOutput(); err != nil && s.writeErr == nil {
			s.writeErr = err
		}
	}
}

// IsEmptyVisibleEndTurn: see responseAccumulator.IsEmptyVisibleEndTurn.
func (s *SSEWriter) IsEmptyVisibleEndTurn() bool {
	return s.acc.IsEmptyVisibleEndTurn()
}

// StoppedEarly: see responseAccumulator.StoppedEarly.
func (s *SSEWriter) StoppedEarly() bool { return s.acc.StoppedEarly() }

// ThinkingLen returns the length of accumulated thinking content.
func (s *SSEWriter) ThinkingLen() int {
	return s.acc.ThinkingBuf.Len()
}

// HasToolUse reports whether a client-visible tool call was recorded this
// round. Server tool calls are excluded, so this answers "does the
// client still owe us a tool result".
func (s *SSEWriter) HasToolUse() bool { return s.acc.HasToolUse }

// SetServerToolNames sets the Kiro names of the tools that the proxy runs itself.
func (s *SSEWriter) SetServerToolNames(names []string) {
	s.acc.serverToolNames = names
}

// ServerToolCalls returns this round's calls of the tools set by
// SetServerToolNames.
func (s *SSEWriter) ServerToolCalls() []ToolCall { return s.acc.ServerToolCalls }

// SetToolNameMap sets the short→original tool name map for response remapping.
func (s *SSEWriter) SetToolNameMap(m map[string]string) {
	s.acc.toolNameMap = m
}

// ResetAccumulator replaces the internal accumulator with a fresh one,
// preserving the SSEWriter's block index and started state for continuation.
func (s *SSEWriter) ResetAccumulator(contextWindowSize int, stopSequences []string, maxTokens int, preCountedInputTokens int) {
	serverToolNames := s.acc.serverToolNames
	nameMap := s.acc.toolNameMap
	s.acc = newAccumulator(contextWindowSize, stopSequences, maxTokens, preCountedInputTokens)
	s.acc.serverToolNames = serverToolNames
	s.acc.toolNameMap = nameMap
	s.activeType = ""
}

func (s *SSEWriter) writeSSE(eventType string, data map[string]any) {
	if s.writeErr != nil {
		return
	}
	b, err := json.Marshal(data)
	if err != nil {
		slog.ErrorContext(s.ctx, "SSE JSON marshal failed", "event", eventType, "err", err)
		return
	}
	_, err = fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", eventType, b)
	if err != nil {
		s.writeErr = err
		return
	}
	if s.flusher != nil {
		s.flusher.Flush()
	}
	s.captureWriterError()
}

// writeRawSSE writes a pre-formatted SSE event using fmt.Fprintf, avoiding map allocation and json.Marshal.
func (s *SSEWriter) writeRawSSE(eventType, format string, args ...any) {
	if s.writeErr != nil {
		return
	}
	_, err := fmt.Fprintf(s.w, "event: "+eventType+"\ndata: "+format+"\n\n", args...)
	if err != nil {
		s.writeErr = err
		return
	}
	if s.flusher != nil {
		s.flusher.Flush()
	}
	s.captureWriterError()
}

func (s *SSEWriter) captureWriterError() {
	if s.writeErr != nil {
		return
	}
	if reporter, ok := s.w.(interface{ Err() error }); ok {
		s.writeErr = reporter.Err()
	}
}

// writeDelta writes a content_block_delta SSE event with a single string field.
func (s *SSEWriter) writeDelta(deltaType, fieldName, value string) {
	escaped, err := json.Marshal(value)
	if err != nil {
		slog.ErrorContext(s.ctx, "SSE JSON marshal failed", "event", deltaType, "err", err)
		return
	}
	s.writeRawSSE("content_block_delta",
		`{"type":"content_block_delta","index":%d,"delta":{"type":"%s","%s":%s}}`,
		s.blockIndex, deltaType, fieldName, escaped)
}
