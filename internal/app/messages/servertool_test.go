package messages

import (
	"reflect"
	"strings"
	"testing"

	"github.com/d-kuro/kirocc/internal/anthropic"
	"github.com/d-kuro/kirocc/internal/reqconv"
)

func TestParseToolSearchInput(t *testing.T) {
	tests := []struct {
		name        string
		input       string
		wantQuery   string
		wantMax     int
		wantErr     bool
		errContains string
	}{
		{
			name:      "valid with max_results",
			input:     `{"query":"foo","max_results":5}`,
			wantQuery: "foo",
			wantMax:   5,
		},
		{
			name:      "valid without max_results",
			input:     `{"query":"bar"}`,
			wantQuery: "bar",
			wantMax:   0,
		},
		{
			name:        "invalid JSON",
			input:       `{broken`,
			wantErr:     true,
			errContains: "parse",
		},
		{
			name:        "empty string",
			input:       ``,
			wantErr:     true,
			errContains: "parse",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			query, maxResults, err := parseToolSearchInput(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil (query=%q, max=%d)", query, maxResults)
				}
				if tt.errContains != "" && !strings.Contains(err.Error(), tt.errContains) {
					t.Errorf("error %q does not contain %q", err.Error(), tt.errContains)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if query != tt.wantQuery {
				t.Errorf("query: got %q, want %q", query, tt.wantQuery)
			}
			if maxResults != tt.wantMax {
				t.Errorf("maxResults: got %d, want %d", maxResults, tt.wantMax)
			}
		})
	}
}

// The next round sees the reasoning of the round it continues, ahead of the
// server tool call.
func TestAppendSearchMessages_ReasoningReplay(t *testing.T) {
	o := &serverToolOrchestrator{}
	reasoning := []anthropic.ContentBlock{
		{Type: anthropic.BlockTypeThinking, Thinking: "plan", Signature: "sig"},
		{Type: anthropic.BlockTypeRedactedThinking, Data: "blob"},
	}
	msgs := o.appendSearchMessages(nil, "srvtoolu_x", map[string]any{"query": "q"}, []string{"tool_a"}, nil, reqconv.NewToolNameMap(), reasoning)
	if len(msgs) != 2 || msgs[0].Role != "assistant" {
		t.Fatalf("msgs = %+v, want an assistant message and its result", msgs)
	}
	blocks := msgs[0].Content.Blocks
	if len(blocks) != 3 || !reflect.DeepEqual(blocks[:2], reasoning) || blocks[2].Type != anthropic.BlockTypeServerToolUse {
		t.Errorf("assistant blocks = %+v, want the reasoning followed by server_tool_use", blocks)
	}
}
