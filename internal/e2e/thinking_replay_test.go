//go:build e2e

package e2e

import "testing"

// TestE2E_ThinkingReplay continues a tool round with its thinking. Kiro checks
// the signature, so the second case covers the retry without thinking.
func TestE2E_ThinkingReplay(t *testing.T) {
	url := newRealServer(t)
	request := func(model string, messages ...any) map[string]any {
		return map[string]any{
			"model": model, "max_tokens": 4096,
			"thinking":      map[string]any{"type": "adaptive"},
			"output_config": map[string]any{"effort": "high"},
			"messages":      messages,
			"tools": []any{map[string]any{"name": "stock", "description": "Number of crates in a warehouse", "input_schema": map[string]any{
				"type": "object", "properties": map[string]any{"warehouse": map[string]any{"type": "string"}}, "required": []string{"warehouse"},
			}}},
		}
	}
	question := map[string]any{"role": "user", "content": "A truck carries 7 crates per trip and makes 6 trips a day. Work out how many crates it moves in 3 days, then look up the stock of warehouse north, then say how many crates are left there. Think carefully."}

	first := postForResult(t, url, request(thinkingModel, question))
	var thinking, signature string
	var toolUse map[string]any
	for _, block := range first.Content.Blocks {
		switch block.Type {
		case "thinking":
			thinking, signature = block.Thinking, block.Signature
		case "tool_use":
			toolUse = map[string]any{"type": "tool_use", "id": block.ID, "name": block.Name, "input": block.Input}
		}
	}
	if signature == "" || toolUse == nil {
		t.Fatalf("first reply = %+v, want signed thinking and a tool call", first)
	}

	tests := []struct {
		name      string
		model     string
		signature string
	}{
		{"valid signature", thinkingModel, signature},
		{"invalid signature", thinkingModel, "AAAA" + signature[4:]},
		{"other model", "claude-haiku-4-5", signature},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := postForResult(t, url, request(tt.model, question,
				map[string]any{"role": "assistant", "content": []any{
					map[string]any{"type": "thinking", "thinking": thinking, "signature": tt.signature}, toolUse,
				}},
				map[string]any{"role": "user", "content": []any{
					map[string]any{"type": "tool_result", "tool_use_id": toolUse["id"], "content": "500 crates"},
				}},
			))
			if result.StopReason != "end_turn" || result.Content.String() == "" {
				t.Errorf("reply = %+v, want a final answer", result)
			}
		})
	}
}
