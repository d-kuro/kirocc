//go:build e2e

package e2e

import (
	"encoding/json/v2"
	"strconv"
	"testing"
)

// thinkingModel does not think unless Kiro receives a thinking field: effort
// alone leaves it off, which is what these tests guard against.
const thinkingModel = "claude-sonnet-5"

func thinkingBody(thinking string, stream bool) string {
	return `{
		"model": "` + thinkingModel + `",
		"max_tokens": 4096,
		"stream": ` + strconv.FormatBool(stream) + `,
		"thinking": ` + thinking + `,
		"output_config": {"effort": "high"},
		"messages": [{"role": "user", "content": "A farmer has 17 sheep. All but 9 run away, then he buys twice as many as remain, then sells a third of the total, rounding down. How many sheep? Think carefully, then answer with the number."}]
	}`
}

func TestE2E_Thinking_NonStreaming(t *testing.T) {
	tests := []struct {
		name         string
		thinking     string
		wantThinking bool // a signed thinking block
		wantText     bool // with readable thinking text
	}{
		{name: "adaptive", thinking: `{"type":"adaptive"}`, wantThinking: true, wantText: true},
		{name: "omitted display", thinking: `{"type":"adaptive","display":"omitted"}`, wantThinking: true},
		{name: "disabled", thinking: `{"type":"disabled"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := postMessages(t, newRealServer(t), thinkingBody(tt.thinking, false))
			defer resp.Body.Close()
			requireStatus(t, resp, 200)

			var result struct {
				StopReason string `json:"stop_reason"`
				Content    []struct {
					Type      string `json:"type"`
					Thinking  string `json:"thinking"`
					Signature string `json:"signature"`
				} `json:"content"`
			}
			if err := json.UnmarshalRead(resp.Body, &result); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			var signed, text bool
			for _, block := range result.Content {
				if block.Type == "thinking" {
					signed = block.Signature != ""
					text = block.Thinking != ""
				}
			}
			if signed != tt.wantThinking || text != tt.wantText {
				t.Errorf("signed thinking = %v, thinking text = %v, want %v, %v", signed, text, tt.wantThinking, tt.wantText)
			}
			if result.StopReason != "end_turn" {
				t.Errorf("stop_reason = %q, want end_turn", result.StopReason)
			}
		})
	}
}

func TestE2E_Thinking_Streaming(t *testing.T) {
	resp := postMessages(t, newRealServer(t), thinkingBody(`{"type":"adaptive"}`, true))
	defer resp.Body.Close()
	requireStatus(t, resp, 200)

	events := readSSEEvents(t, resp.Body)
	requireSSEContains(t, events, "thinking_delta")
	requireSSEContains(t, events, "signature_delta")
	requireSSEEventField(t, events, "message_delta", "stop_reason", "end_turn")
}
