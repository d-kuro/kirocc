package server

import (
	"fmt"
	"io"
	"strings"
	"testing"
)

// Kiro counts real tokens and kirocc only estimates them, so kirocc must not cut
// a response that Kiro already limits. It still cuts where Kiro cannot: models
// without the field, and limits under Kiro's minimum.
func TestE2E_MaxTokens(t *testing.T) {
	// 5000 characters are about 1250 estimated tokens.
	text := strings.Repeat("a", 5000)
	const advisorTool = `,"tools":[{"type":"advisor_20260301","name":"advisor","model":"claude-opus-5"}]`

	tests := []struct {
		name       string
		model      string
		maxTokens  int
		tools      string
		wantFields string // JSON of additionalModelRequestFields
		wantLen    int
		wantStop   string
	}{
		{name: "limited by Kiro", model: "claude-sonnet-5", maxTokens: 1100, wantFields: `{"max_tokens":1100}`, wantLen: 5000, wantStop: "end_turn"},
		{name: "limited by Kiro, server tool path", model: "claude-sonnet-5", maxTokens: 1100, tools: advisorTool, wantFields: `{"max_tokens":1100}`, wantLen: 5000, wantStop: "end_turn"},
		{name: "under Kiro's minimum", model: "claude-sonnet-5", maxTokens: 100, wantFields: `{"max_tokens":1024}`, wantLen: 400, wantStop: "max_tokens"},
		{name: "under Kiro's minimum, server tool path", model: "claude-sonnet-5", maxTokens: 100, tools: advisorTool, wantFields: `{"max_tokens":1024}`, wantLen: 400, wantStop: "max_tokens"},
		{name: "model without the field", model: "claude-haiku-4-5", maxTokens: 1100, wantFields: `null`, wantLen: 4400, wantStop: "max_tokens"},
	}
	for _, tt := range tests {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tt.name, stream), func(t *testing.T) {
				client := &capturingClient{events: textEvents(text)}
				srv := newE2EServer(t, client)
				defer srv.Close()

				resp := postMessages(t, srv.URL, fmt.Sprintf(
					`{"model":%q,"max_tokens":%d,"stream":%t,"messages":[{"role":"user","content":"hi"}]%s}`,
					tt.model, tt.maxTokens, stream, tt.tools))
				defer func() { _ = resp.Body.Close() }()
				requireStatus(t, resp, 200)
				body, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Fatal(err)
				}
				requireCaptured(t, client)

				if got := string(mustJSON(client.captured.AdditionalModelRequestFields)); got != tt.wantFields {
					t.Errorf("additionalModelRequestFields = %s, want %s", got, tt.wantFields)
				}
				if got := strings.Count(string(body), "aaaaaaaaaa") * 10; got != tt.wantLen {
					t.Errorf("text length = %d, want %d", got, tt.wantLen)
				}
				if !strings.Contains(string(body), `"stop_reason":"`+tt.wantStop+`"`) {
					t.Errorf("want stop_reason %s in:\n%s", tt.wantStop, body)
				}
			})
		}
	}
}
