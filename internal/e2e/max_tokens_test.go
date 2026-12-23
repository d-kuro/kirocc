//go:build e2e

package e2e

import "testing"

func TestE2E_MaxTokens(t *testing.T) {
	url := newRealServer(t)
	const maxTokens = 1024
	writeTool := map[string]any{"name": "Write", "description": "Write a file", "input_schema": map[string]any{
		"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"}}, "required": []string{"path", "content"},
	}}
	tests := []struct {
		name   string
		prompt string
		tools  []any
	}{
		{"text", "Write the numbers from 1 to 2000 in English words, one per line. Do not stop early.", nil},
		{"tool call", "Call the Write tool once. path is /tmp/numbers.txt. content is the numbers from 1 to 2000 in English words, one per line. Write all of them.", []any{writeTool}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := postForResult(t, url, map[string]any{
				"model": "claude-haiku-5-5", "max_tokens": maxTokens, "tools": tt.tools,
				"messages": []any{map[string]any{"role": "user", "content": tt.prompt}},
			})
			if result.StopReason != "max_tokens" {
				t.Errorf("stop_reason = %q, want max_tokens", result.StopReason)
			}
			if got := result.Usage.OutputTokens; got > maxTokens {
				t.Errorf("output_tokens = %d, want at most %d", got, maxTokens)
			}
			t.Logf("output_tokens = %d, blocks = %d", result.Usage.OutputTokens, len(result.Content.Blocks))
		})
	}
}
