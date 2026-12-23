package reqconv

import (
	"encoding/json/v2"
	"slices"
	"testing"

	"github.com/d-kuro/kirocc/internal/anthropic"
)

// Kiro checks the signature, not the text, and ignores thinking signed by
// another model, so every signed block goes back wherever it stands.
func TestBuildPayload_SignedThinkingReplay(t *testing.T) {
	thinking := func(text, signature string) anthropic.ContentBlock {
		return anthropic.ContentBlock{Type: anthropic.BlockTypeThinking, Thinking: text, Signature: signature}
	}
	text := anthropic.ContentBlock{Type: anthropic.BlockTypeText, Text: "answer"}
	toolUse := anthropic.ContentBlock{Type: anthropic.BlockTypeToolUse, ID: "toolu_1", Name: "read", Input: map[string]any{}}
	toolResult := anthropic.Message{Role: "user", Content: anthropic.MessageContent{Blocks: []anthropic.ContentBlock{
		{Type: anthropic.BlockTypeToolResult, ToolUseID: "toolu_1", Content: anthropic.MessageContent{Text: "ok"}},
	}}}
	assistant := func(blocks ...anthropic.ContentBlock) anthropic.Message {
		return anthropic.Message{Role: "assistant", Content: anthropic.MessageContent{Blocks: blocks}}
	}
	question := anthropic.Message{Role: "user", Content: anthropic.MessageContent{Text: "question"}}

	tests := []struct {
		name string
		msgs []anthropic.Message
		want []string // JSON of reasoningContent per assistant history entry
	}{
		{
			name: "tool round in flight",
			msgs: []anthropic.Message{question, assistant(thinking("plan", "sig"), toolUse), toolResult},
			want: []string{`{"reasoningText":{"text":"plan","signature":"sig"}}`},
		},
		{
			name: "completed turns",
			msgs: []anthropic.Message{
				question, assistant(thinking("plan", "sig-1"), toolUse), toolResult,
				assistant(thinking("wrap up", "sig-2"), text), question,
			},
			want: []string{
				`{"reasoningText":{"text":"plan","signature":"sig-1"}}`,
				`{"reasoningText":{"text":"wrap up","signature":"sig-2"}}`,
			},
		},
		{
			name: "display omitted",
			msgs: []anthropic.Message{question, assistant(thinking("", "sig"), text), question},
			want: []string{`{"reasoningText":{"text":"","signature":"sig"}}`},
		},
		{
			name: "unsigned",
			msgs: []anthropic.Message{question, assistant(thinking("plan", ""), text), question},
			want: []string{`null`},
		},
		{
			// Kiro takes one reasoning entry per message.
			name: "last signed block of a message",
			msgs: []anthropic.Message{question, assistant(thinking("first", "sig-1"), text, thinking("second", "sig-2"), toolUse), toolResult},
			want: []string{`{"reasoningText":{"text":"second","signature":"sig-2"}}`},
		},
		{
			name: "server tool rounds packed in one message",
			msgs: []anthropic.Message{
				question,
				assistant(
					thinking("ask", "sig-1"),
					anthropic.ContentBlock{Type: anthropic.BlockTypeServerToolUse, ID: "srvtoolu_1", Name: "advisor", Input: map[string]any{}},
					advisorResultBlock("srvtoolu_1", "advice"),
					thinking("apply", "sig-2"), text,
				),
				question,
			},
			want: []string{
				`{"reasoningText":{"text":"ask","signature":"sig-1"}}`,
				`{"reasoningText":{"text":"apply","signature":"sig-2"}}`,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payload, _, err := BuildPayload(&anthropic.Request{
				Messages: tt.msgs,
				Tools:    []anthropic.Tool{{Name: "read", InputSchema: map[string]any{"type": "object"}}},
			}, BuildOptions{ModelID: "claude-sonnet-5"})
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, entry := range payload.ConversationState.History {
				if arm := entry.AssistantResponseMessage; arm != nil {
					data, err := json.Marshal(arm.ReasoningContent)
					if err != nil {
						t.Fatal(err)
					}
					got = append(got, string(data))
				}
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("reasoningContent = %v, want %v", got, tt.want)
			}
		})
	}
}
