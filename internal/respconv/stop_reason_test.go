package respconv

import (
	"context"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/d-kuro/kirocc/internal/kiroproto"
)

func TestUpstreamStopReason(t *testing.T) {
	text := kiroproto.Event{Type: kiroproto.EventAssistantResponse, Content: "partial answer"}
	thinking := kiroproto.Event{Type: kiroproto.EventReasoningContent, ThinkingText: "hmm"}
	toolUse := kiroproto.Event{Type: kiroproto.EventToolUse, ToolStop: true, ToolUseID: "toolu_1", ToolName: "read", ToolInput: `{}`}
	stop := func(reason string) kiroproto.Event {
		return kiroproto.Event{Type: kiroproto.EventMetadata, StopReason: reason}
	}

	tests := []struct {
		name          string
		events        []kiroproto.Event
		stopSequences []string
		wantReason    string
		wantSequence  any
		wantDetails   any
		wantRetry     bool // IsEmptyVisibleEndTurn
	}{
		{
			name:       "END_TURN",
			events:     []kiroproto.Event{text, stop("END_TURN")},
			wantReason: "end_turn",
		},
		{
			name:       "missing stop reason",
			events:     []kiroproto.Event{text},
			wantReason: "end_turn",
		},
		{
			name:       "unknown stop reason",
			events:     []kiroproto.Event{text, stop("SOMETHING_NEW")},
			wantReason: "end_turn",
		},
		{
			name:       "tool calls decide over END_TURN, which GPT models send",
			events:     []kiroproto.Event{toolUse, stop("END_TURN")},
			wantReason: "tool_use",
		},
		{
			name:       "TOOL_USE without a client-visible call",
			events:     []kiroproto.Event{text, stop("TOOL_USE")},
			wantReason: "end_turn",
		},
		{
			name:       "MAX_TOKENS",
			events:     []kiroproto.Event{text, stop("MAX_TOKENS")},
			wantReason: "max_tokens",
		},
		{
			name:       "MAX_TOKENS outranks a possibly cut-off tool call",
			events:     []kiroproto.Event{toolUse, stop("MAX_TOKENS")},
			wantReason: "max_tokens",
		},
		{
			name:       "MAX_TOKENS during thinking is not retried",
			events:     []kiroproto.Event{thinking, stop("MAX_TOKENS")},
			wantReason: "max_tokens",
		},
		{
			name:       "END_TURN with thinking only is retried",
			events:     []kiroproto.Event{thinking, stop("END_TURN")},
			wantReason: "end_turn",
			wantRetry:  true,
		},
		{
			name:       "MODEL_CONTEXT_WINDOW_EXCEEDED",
			events:     []kiroproto.Event{text, stop("MODEL_CONTEXT_WINDOW_EXCEEDED")},
			wantReason: "model_context_window_exceeded",
		},
		{
			name:       "COMPACTION_REQUIRED_FOR_MODEL_HANDOFF is not retried",
			events:     []kiroproto.Event{thinking, stop("COMPACTION_REQUIRED_FOR_MODEL_HANDOFF")},
			wantReason: "model_context_window_exceeded",
		},
		{
			name:       "PAUSE_TURN",
			events:     []kiroproto.Event{text, stop("PAUSE_TURN")},
			wantReason: "pause_turn",
		},
		{
			name: "refusal with details replaces tool_use",
			events: []kiroproto.Event{toolUse, {
				Type:               kiroproto.EventMetadata,
				StopReason:         "CONTENT_FILTERED",
				RefusalCategory:    "FRONTIER_LLM",
				RefusalExplanation: "declined",
			}},
			wantReason:  "refusal",
			wantDetails: map[string]any{"type": "refusal", "category": "frontier_llm", "explanation": "declined"},
		},
		{
			name:        "refusal without details during thinking is not retried",
			events:      []kiroproto.Event{thinking, stop("CONTENT_FILTERED")},
			wantReason:  "refusal",
			wantDetails: map[string]any{"type": "refusal", "category": nil, "explanation": nil},
		},
		{
			name: "refusal with an unknown category drops the explanation",
			events: []kiroproto.Event{{
				Type:               kiroproto.EventMetadata,
				StopReason:         "CONTENT_FILTERED",
				RefusalCategory:    "UNKNOWN",
				RefusalExplanation: "declined",
			}},
			wantReason:  "refusal",
			wantDetails: map[string]any{"type": "refusal", "category": nil, "explanation": nil},
		},
		{
			name: "a later metadata event without a reason keeps the earlier one",
			events: []kiroproto.Event{text, stop("MAX_TOKENS"),
				{Type: kiroproto.EventMetadata, InputTokens: 3, OutputTokens: 1}},
			wantReason: "max_tokens",
		},
		{
			name:          "adapter-side stop sequence wins",
			events:        []kiroproto.Event{{Type: kiroproto.EventAssistantResponse, Content: "a STOP b"}, stop("MAX_TOKENS")},
			stopSequences: []string{"STOP"},
			wantReason:    "stop_sequence",
			wantSequence:  "STOP",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			check := func(t *testing.T, got map[string]any, retry bool) {
				t.Helper()
				if got["stop_reason"] != tt.wantReason {
					t.Errorf("stop_reason = %v, want %q", got["stop_reason"], tt.wantReason)
				}
				if got["stop_sequence"] != tt.wantSequence {
					t.Errorf("stop_sequence = %v, want %v", got["stop_sequence"], tt.wantSequence)
				}
				details, ok := got["stop_details"]
				if !ok {
					t.Error("stop_details missing, want it present (null unless refused)")
				}
				if !reflect.DeepEqual(details, tt.wantDetails) {
					t.Errorf("stop_details = %v, want %v", details, tt.wantDetails)
				}
				if retry != tt.wantRetry {
					t.Errorf("IsEmptyVisibleEndTurn() = %v, want %v", retry, tt.wantRetry)
				}
			}

			t.Run("non-streaming", func(t *testing.T) {
				acc := NewNonStreamingAccumulator(200_000, tt.stopSequences, 0, 0)
				for _, e := range tt.events {
					acc.ProcessEvent(e)
				}
				resp, _ := acc.BuildResponse("m")
				check(t, resp, acc.IsEmptyVisibleEndTurn())
			})

			t.Run("streaming", func(t *testing.T) {
				w := httptest.NewRecorder()
				sw := NewSSEWriter(context.Background(), w, "m", 200_000, tt.stopSequences, 0, 0)
				feedSSE(t, sw, tt.events)
				for _, ev := range sseEvents(t, w.Body.String()) {
					if ev["type"] == "message_delta" {
						check(t, ev["delta"].(map[string]any), sw.IsEmptyVisibleEndTurn())
						return
					}
				}
				t.Fatal("no message_delta event")
			})
		})
	}
}

// The server-tool loop hands the frames after an intercepted call to
// RecordTail, so a truncation reported there must still reach the client.
func TestSSEWriter_RecordTail_StopReason(t *testing.T) {
	w := httptest.NewRecorder()
	sw := NewSSEWriter(context.Background(), w, "m", 200_000, nil, 0, 0)
	sw.RecordTail(kiroproto.Event{Type: kiroproto.EventMetadata, StopReason: "MAX_TOKENS"})
	if w.Body.Len() != 0 {
		t.Fatalf("RecordTail wrote SSE bytes: %s", w.Body.String())
	}
	if err := sw.Finish(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(w.Body.String(), `"stop_reason":"max_tokens"`) {
		t.Errorf("stop reason from the tail was lost:\n%s", w.Body.String())
	}
}

// Kiro sends the signature in its own event after the thinking text, and on its
// own when display is "omitted".
func TestThinkingSignature(t *testing.T) {
	signature := kiroproto.Event{Type: kiroproto.EventReasoningContent, Signature: "sig"}
	text := func(s string) kiroproto.Event {
		return kiroproto.Event{Type: kiroproto.EventAssistantResponse, Content: s}
	}
	thinking := func(s string) kiroproto.Event {
		return kiroproto.Event{Type: kiroproto.EventReasoningContent, ThinkingText: s}
	}

	tests := []struct {
		name         string
		events       []kiroproto.Event
		wantThinking string
		wantDeltas   []string // delta types of the first block
		wantRetry    bool
	}{
		{
			name:         "after the thinking text",
			events:       []kiroproto.Event{thinking("h"), thinking("mm"), signature, text("answer")},
			wantThinking: "hmm",
			wantDeltas:   []string{"thinking_delta", "thinking_delta", "signature_delta"},
		},
		{
			name:       "without thinking text",
			events:     []kiroproto.Event{signature, text("answer")},
			wantDeltas: []string{"thinking_delta", "signature_delta"},
		},
		{
			name:       "alone",
			events:     []kiroproto.Event{signature},
			wantDeltas: []string{"thinking_delta", "signature_delta"},
			wantRetry:  true,
		},
		{
			name:         "after thinking tags",
			events:       []kiroproto.Event{text("<thinking>hmm</thinking>"), signature, text("answer")},
			wantThinking: "hmm",
			wantDeltas:   []string{"thinking_delta", "signature_delta"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Run("non-streaming", func(t *testing.T) {
				acc := NewNonStreamingAccumulator(200_000, nil, 0, 0)
				for _, e := range tt.events {
					acc.ProcessEvent(e)
				}
				resp, _ := acc.BuildResponse("m")
				want := map[string]any{"type": "thinking", "thinking": tt.wantThinking, "signature": "sig"}
				content := resp["content"].([]any)
				if len(content) == 0 || !reflect.DeepEqual(content[0], want) {
					t.Errorf("content = %v, want first block %v", content, want)
				}
				if got := acc.IsEmptyVisibleEndTurn(); got != tt.wantRetry {
					t.Errorf("IsEmptyVisibleEndTurn() = %v, want %v", got, tt.wantRetry)
				}
			})

			t.Run("streaming", func(t *testing.T) {
				w := httptest.NewRecorder()
				sw := NewSSEWriter(context.Background(), w, "m", 200_000, nil, 0, 0)
				feedSSE(t, sw, tt.events)

				// Collect what the first block, index 0, was assembled from.
				var blockType, thinking, sig string
				var deltas []string
				for _, ev := range sseEvents(t, w.Body.String()) {
					if ev["index"] != float64(0) {
						continue
					}
					if block, ok := ev["content_block"].(map[string]any); ok {
						blockType, _ = block["type"].(string)
					}
					if delta, ok := ev["delta"].(map[string]any); ok {
						deltas = append(deltas, delta["type"].(string))
						switch delta["type"] {
						case "thinking_delta":
							thinking += delta["thinking"].(string)
						case "signature_delta":
							sig += delta["signature"].(string)
						}
					}
				}
				if blockType != "thinking" || thinking != tt.wantThinking || sig != "sig" {
					t.Errorf("first block = (%q, thinking %q, signature %q), want (thinking, %q, sig):\n%s",
						blockType, thinking, sig, tt.wantThinking, w.Body.String())
				}
				if !slices.Equal(deltas, tt.wantDeltas) {
					t.Errorf("first block deltas = %v, want %v", deltas, tt.wantDeltas)
				}
				if got := sw.IsEmptyVisibleEndTurn(); got != tt.wantRetry {
					t.Errorf("IsEmptyVisibleEndTurn() = %v, want %v", got, tt.wantRetry)
				}
			})
		})
	}
}

// Once the answer has started, the block that <thinking> tags opened is closed.
// A signature arriving then must not open a thinking block after the text:
// Claude Code keeps only the text that follows the last thinking block.
func TestSSEWriter_SignatureAfterTaggedAnswer(t *testing.T) {
	w := httptest.NewRecorder()
	sw := NewSSEWriter(context.Background(), w, "m", 200_000, nil, 0, 0)
	feedSSE(t, sw, []kiroproto.Event{
		{Type: kiroproto.EventAssistantResponse, Content: "<thinking>hmm</thinking>answer"},
		{Type: kiroproto.EventReasoningContent, Signature: "sig"},
	})
	blocks, _ := sseBlockOrder(t, w.Body.String())
	if want := []string{"thinking", "text"}; !slices.Equal(blocks, want) {
		t.Errorf("blocks = %v, want %v", blocks, want)
	}
}
