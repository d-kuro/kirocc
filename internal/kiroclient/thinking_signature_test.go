package kiroclient

import (
	"encoding/json/v2"
	"io"
	"net/http"
	"slices"
	"testing"

	"github.com/d-kuro/kirocc/internal/kiroproto"
)

// A signature Kiro did not issue, for example from a conversation started on
// another provider, must not fail every following request.
func TestHTTPClient_InvalidThinkingSignature(t *testing.T) {
	const invalidSignature = "{\"__type\":\"com.amazon.kiro.runtimeservice#ValidationException\",\"message\":\"messages.1.content.0: Invalid `signature` in `thinking` block\",\"reason\":\"THINKING_SIGNATURE_INVALID\"}"

	tests := []struct {
		name       string
		statuses   []int  // status per call
		wantReason []bool // per call: does the body carry reasoningContent
		wantErr    bool
	}{
		{name: "retried without thinking", statuses: []int{400, 200}, wantReason: []bool{true, false}},
		{name: "retried once", statuses: []int{400, 400}, wantReason: []bool{true, false}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotReason []bool
			srv := newTCP4TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				var p kiroproto.Payload
				if err := json.Unmarshal(body, &p); err != nil {
					t.Errorf("decode request: %v", err)
				}
				call := len(gotReason)
				gotReason = append(gotReason, p.ConversationState.History[1].AssistantResponseMessage.ReasoningContent != nil)
				if call >= len(tt.statuses) {
					t.Errorf("unexpected call %d", call+1)
					w.WriteHeader(http.StatusTeapot)
					return
				}
				if tt.statuses[call] == http.StatusOK {
					w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
					return
				}
				w.WriteHeader(tt.statuses[call])
				_, _ = io.WriteString(w, invalidSignature)
			}))
			defer srv.Close()

			payload := &kiroproto.Payload{ConversationState: kiroproto.ConversationState{History: []kiroproto.HistoryEntry{
				{UserInputMessage: &kiroproto.HistoryUserInputMessage{Content: "hi"}},
				{AssistantResponseMessage: &kiroproto.AssistantResponseMessage{
					Content:          "hello",
					ReasoningContent: &kiroproto.ReasoningContent{ReasoningText: &kiroproto.ReasoningText{Text: "plan", Signature: "foreign"}},
				}},
			}}}
			resp, err := NewHTTPClient(WithBaseURL(srv.URL)).GenerateAssistantResponse(t.Context(), "tok", payload, "us-east-1")
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, want error %v", err, tt.wantErr)
			}
			if err == nil {
				_ = resp.Body.Close()
			}
			if !slices.Equal(gotReason, tt.wantReason) {
				t.Errorf("reasoningContent per call = %v, want %v", gotReason, tt.wantReason)
			}
			if payload.ConversationState.History[1].AssistantResponseMessage.ReasoningContent == nil {
				t.Error("the caller's payload was changed")
			}
		})
	}
}
