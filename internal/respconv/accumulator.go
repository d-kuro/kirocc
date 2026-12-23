package respconv

import (
	"strings"

	"github.com/d-kuro/kirocc/internal/anthropic"
)

// EventDelta holds the per-event delta information produced by responseAccumulator.
type EventDelta struct {
	// HasAssistantContent excludes empty thinking tags, but includes content
	// held by the tag/stop parser that has not produced a delta yet.
	HasAssistantContent bool
	TextDelta           string
	ThinkingDelta       string
	Signature           string
	RedactedContent     string
	ToolStop            bool
	ToolUseID           string
	ToolName            string
	ToolInput           string
	IsError             bool
	ErrorMessage        string
	// Stop signal fields — set when adapter-side stop is triggered.
	StopSignal   bool
	StopReason   string // anthropic.StopReasonStopSequence or anthropic.StopReasonMaxTokens
	StopSequence string // matched stop sequence (only for stop_sequence)
}

// responseAccumulator tracks shared state across streaming and non-streaming response processing.
type responseAccumulator struct {
	// Accumulated full text (for non-streaming).
	TextBuf     strings.Builder
	ThinkingBuf strings.Builder
	// Tool calls.
	ToolCalls      []ToolCall
	HasToolUse     bool
	ToolParseError bool
	// Token usage.
	HasMetadata           bool
	InputTokens           int
	OutputTokens          int
	CacheReadInputTokens  int
	CacheWriteInputTokens int
	// Context usage from contextUsageEvent.
	HasContextUsage        bool
	ContextUsagePercentage float64
	ContextWindowSize      int // set externally by SSEWriter / BuildNonStreamingResponse
	// Credit usage from meteringEvent.
	HasCredits bool
	Credits    float64
	// Signature from reasoningContentEvent.
	Signature string
	// Redacted reasoning blobs from reasoningContentEvent (GPT 5.6). Kept as
	// separate blocks; base64 blobs must never be concatenated.
	RedactedContents []string
	// Conversation metadata.
	ConversationID string
	// Text presence.
	HasText bool
	// Adapter-side stop tracking.
	LocalStop    bool
	StopReason   string // anthropic.StopReasonStopSequence or anthropic.StopReasonMaxTokens
	StopSequence string // matched stop sequence value
	// Upstream stop reason from metadataEvent, in Kiro's vocabulary.
	UpstreamStopReason string
	RefusalCategory    string
	RefusalExplanation string
	// Stop sequence detection.
	stopSequences  []string
	stopSeqMaxKeep int    // precomputed max(len(s)-1) across stop sequences
	stopSeqPending string // trailing buffer for cross-chunk boundary matching
	// Pre-counted input tokens from tiktoken (set before streaming starts).
	PreCountedInputTokens int
	// Max tokens budget enforcement.
	maxTokensBudget int // 0 = no enforcement
	outputRuneCount int // cumulative rune count across all output content
	// Thinking tag parser state.
	thinkingTagInside        bool   // currently inside <thinking> tags
	thinkingTagBuf           string // buffer for partial tag matching across chunk boundaries
	suppressReasoningContent bool   // true if <thinking> tags were detected (guards against double-counting with reasoningContentEvent)
	// dropToolNames, when set, causes ProcessEvent to skip recording tool_use
	// events with these names in HasToolUse/ToolCalls (used by the server-tool
	// orchestrator for the synthetic ToolSearch and advisor tools).
	dropToolNames map[string]struct{}
	// toolNameMap maps shortened tool names back to originals (short→original).
	// When set, tool names from Kiro responses are restored before emitting to the client.
	toolNameMap map[string]string
}

// newAccumulator creates a responseAccumulator with common initialization.
func newAccumulator(contextWindowSize int, stopSequences []string, maxTokens int, preCountedInputTokens int) responseAccumulator {
	acc := responseAccumulator{
		ContextWindowSize:     contextWindowSize,
		maxTokensBudget:       maxTokens,
		PreCountedInputTokens: preCountedInputTokens,
	}
	acc.initStopSequences(stopSequences)
	return acc
}

// setDropToolNames replaces the set of tool names filtered from recording.
func (a *responseAccumulator) setDropToolNames(names []string) {
	if len(names) == 0 {
		a.dropToolNames = nil
		return
	}
	set := make(map[string]struct{}, len(names))
	for _, n := range names {
		set[n] = struct{}{}
	}
	a.dropToolNames = set
}

// IsEmptyVisibleEndTurn reports whether the response ended its turn with
// reasoning content (thinking text, a bare signature, or redacted blobs) but no
// visible text — the client would see an empty response, so the caller retries.
// Any other stop reason explains the missing text to the client.
func (a *responseAccumulator) IsEmptyVisibleEndTurn() bool {
	if reason, _ := a.resolveStopReason(); reason != anthropic.StopReasonEndTurn {
		return false
	}
	hasReasoning := a.ThinkingBuf.Len() > 0 || a.Signature != "" || len(a.RedactedContents) > 0
	return hasReasoning && a.TextBuf.Len() == 0
}

// accumulateThinking applies max_tokens budget to thinking content and writes to ThinkingBuf.
// Sets ThinkingDelta and StopSignal on the delta as appropriate.
func (a *responseAccumulator) accumulateThinking(thought string, d *EventDelta) {
	thought = a.applyMaxTokensBudget(thought)
	if thought != "" {
		a.ThinkingBuf.WriteString(thought)
		d.ThinkingDelta = thought
	}
	if a.LocalStop {
		d.StopSignal = true
		d.StopReason = a.StopReason
	}
}

// FinalizeStream flushes thinking tags and stop sequence buffers, routing any
// remaining content to the appropriate accumulator buffers. Returns the text
// and thinking deltas to emit. This consolidates the finalize logic shared by
// streaming and non-streaming paths. It runs wherever a run of text ends: at
// each tool call as well as at the end of the stream.
func (a *responseAccumulator) FinalizeStream() (textDelta, thinkingDelta string) {
	// 1. Finalize thinking tags.
	if textOut, thinkingOut := a.finalizeThinkingTags(); textOut != "" || thinkingOut != "" {
		if thinkingOut != "" {
			d := EventDelta{}
			a.accumulateThinking(thinkingOut, &d)
			thinkingDelta = d.ThinkingDelta
		}
		if textOut != "" {
			a.HasText = true
			if len(a.stopSequences) > 0 {
				textOut = a.applyStopSequenceFilter(textOut)
			}
			if textOut != "" && !a.LocalStop {
				textOut = a.applyMaxTokensBudget(textOut)
			}
			if textOut != "" {
				a.TextBuf.WriteString(textOut)
				textDelta = textOut
			}
		}
	}

	// 2. Flush stop sequence pending buffer.
	if remaining := a.flushStopSeqPending(); remaining != "" && !a.LocalStop {
		remaining = a.applyMaxTokensBudget(remaining)
		if remaining != "" {
			a.TextBuf.WriteString(remaining)
			textDelta += remaining
		}
	}

	return textDelta, thinkingDelta
}
