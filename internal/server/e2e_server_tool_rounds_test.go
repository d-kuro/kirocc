package server

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/d-kuro/kirocc/internal/kiroproto"
	"github.com/d-kuro/kirocc/internal/websearch"
)

// Every server tool call of a round runs and is answered, as on the Anthropic
// API. A repeated call does not run again.
func TestE2E_ServerTools_SeveralCallsInOneRound(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			provider := &stubSearch{results: []websearch.Result{{Title: "Hit", URL: "https://example.com/hit"}}}
			client := &multiResponseClient{responses: [][]any{
				slices.Concat(
					[]any{"reasoningContentEvent", mustJSON(map[string]string{"text": "Two lookups.", "signature": "sig-1"})},
					toolUseEvent("call-1", "web_search", `{"query":"Oslo"}`),
					toolUseEvent("call-2", "web_search", `{"query":"Bergen"}`),
					toolUseEvent("call-3", "web_search", `{"query": "Oslo"}`),
				),
				textEvents("both found"),
			}}
			srv := newE2EServerWithWebSearch(t, client, provider)
			defer srv.Close()

			resp := postMessages(t, srv.URL, strings.Replace(webSearchRequest, `"max_tokens":1024`, fmt.Sprintf(`"max_tokens":1024,"stream":%t`, stream), 1))
			defer func() { _ = resp.Body.Close() }()
			requireStatus(t, resp, 200)
			body := readAll(t, resp)

			if want := []string{"Oslo", "Bergen"}; !slices.Equal(provider.queries, want) {
				t.Errorf("searches = %v, want %v", provider.queries, want)
			}
			for block, want := range map[string]int{`"type":"server_tool_use"`: 2, `"type":"web_search_tool_result"`: 2, "both found": 1} {
				if got := strings.Count(body, block); got != want {
					t.Errorf("%s appears %d times, want %d:\n%s", block, got, want, body)
				}
			}
			if client.callCount != 2 {
				t.Fatalf("upstream calls = %d, want 2", client.callCount)
			}

			// The next round sees one assistant message with both calls and its
			// reasoning, and one user message with both results.
			state := client.payloads[1].ConversationState
			assistant := state.History[len(state.History)-1].AssistantResponseMessage
			var calls, answers []string
			for _, use := range assistant.ToolUses {
				calls = append(calls, use.ToolUseID)
			}
			for _, result := range state.CurrentMessage.UserInputMessage.UserInputMessageContext.ToolResults {
				answers = append(answers, result.ToolUseID)
			}
			if len(calls) != 2 || !slices.Equal(calls, answers) {
				t.Errorf("calls = %v, answers = %v, want the same two IDs", calls, answers)
			}
			if r := assistant.ReasoningContent; r == nil || r.ReasoningText == nil || r.ReasoningText.Signature != "sig-1" {
				t.Errorf("reasoningContent = %+v, want the round's signed thinking", r)
			}
			var assistants int
			for _, entry := range state.History {
				if entry.AssistantResponseMessage != nil {
					assistants++
				}
			}
			if assistants != 1 {
				t.Errorf("assistant messages = %d, want 1", assistants)
			}
		})
	}
}

// The client answers its own call on the next turn. That call must still precede
// its result after the server tool rounds are unpacked.
func TestE2E_ServerTools_ClientToolCallInTheSameRound(t *testing.T) {
	const tools = `"tools":[{"type":"web_search_20250305","name":"web_search"},{"name":"Read","input_schema":{"type":"object"}}]`
	client := &multiResponseClient{responses: [][]any{
		slices.Concat(
			toolUseEvent("call-1", "web_search", `{"query":"Oslo"}`),
			toolUseEvent("read-1", "Read", `{}`),
			toolUseEvent("call-2", "web_search", `{"query":"Bergen"}`),
		),
		textEvents("done"),
	}}
	srv := newE2EServerWithWebSearch(t, client, &stubSearch{})
	defer srv.Close()

	resp := postMessages(t, srv.URL, `{"model":"claude-sonnet-5","messages":[{"role":"user","content":"hi"}],`+tools+`}`)
	defer func() { _ = resp.Body.Close() }()
	requireStatus(t, resp, 200)
	var reply struct {
		Content jsontext.Value `json:"content"`
	}
	if err := json.UnmarshalRead(resp.Body, &reply); err != nil {
		t.Fatal(err)
	}

	next := postMessages(t, srv.URL, fmt.Sprintf(`{"model":"claude-sonnet-5","messages":[{"role":"user","content":"hi"},
		{"role":"assistant","content":%s},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"read-1","content":"file text"}]}],%s}`, reply.Content, tools))
	defer func() { _ = next.Body.Close() }()
	requireStatus(t, next, 200)

	state := client.payloads[1].ConversationState
	results := state.CurrentMessage.UserInputMessage.UserInputMessageContext.ToolResults
	if !slices.ContainsFunc(results, func(r kiroproto.ToolResult) bool { return r.ToolUseID == "read-1" }) {
		t.Errorf("tool results = %+v, want the result of read-1", results)
	}
	uses := state.History[len(state.History)-1].AssistantResponseMessage.ToolUses
	if !slices.ContainsFunc(uses, func(u kiroproto.HistoryToolUse) bool { return u.ToolUseID == "read-1" }) {
		t.Errorf("last assistant tool uses = %+v, want read-1", uses)
	}
}

// The advisor takes no input, so calls that differ in it are one consultation.
func TestE2E_Advisor_RepeatedCallInOneRound(t *testing.T) {
	client := &multiResponseClient{responses: [][]any{
		slices.Concat(toolUseEvent("call-1", "advisor", `{}`), toolUseEvent("call-2", "advisor", `{"question":"x"}`)),
		advisorAdviceEvents("Start with the contract layer."),
		textEvents("done"),
	}}
	srv := newE2EServerWithClient(t, client)
	defer srv.Close()

	resp := postMessages(t, srv.URL, advisorNonStreamingRequest)
	defer func() { _ = resp.Body.Close() }()
	requireStatus(t, resp, 200)
	if body := readAll(t, resp); strings.Count(body, `"type":"advisor_tool_result"`) != 1 || client.callCount != 3 {
		t.Errorf("upstream calls = %d, want 3 with one consultation:\n%s", client.callCount, body)
	}
}

// max_tokens bounds the whole reply, not each round of a server tool loop.
func TestE2E_ServerTools_MaxTokensAcrossRounds(t *testing.T) {
	answer := strings.Repeat("a", 1000)
	tests := []struct {
		name       string
		model      string
		maxTokens  int
		firstRound int    // output tokens of the round that searches, at 4 characters each
		wantFields string // additionalModelRequestFields of the second round
		wantLen    int
		wantStop   string
		wantCalls  int
	}{
		{name: "enforced by Kiro", model: "claude-sonnet-5", maxTokens: 4000, firstRound: 1500, wantFields: `{"max_tokens":2500}`, wantLen: 1000, wantStop: "end_turn", wantCalls: 2},
		{name: "less left than Kiro's minimum", model: "claude-sonnet-5", maxTokens: 2000, firstRound: 1900, wantFields: `{"max_tokens":1024}`, wantLen: 400, wantStop: "max_tokens", wantCalls: 2},
		{name: "model without the field", model: "claude-haiku-4-5", maxTokens: 1100, firstRound: 1000, wantFields: `null`, wantLen: 400, wantStop: "max_tokens", wantCalls: 2},
		{name: "nothing left", model: "claude-sonnet-5", maxTokens: 1500, firstRound: 1500, wantStop: "max_tokens", wantCalls: 1},
	}
	for _, tt := range tests {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tt.name, stream), func(t *testing.T) {
				provider := &stubSearch{results: []websearch.Result{{Title: "Hit", URL: "https://example.com/hit"}}}
				// The search input is output of the model too.
				firstText := strings.Repeat("b", tt.firstRound*4-len(`{"query":"q"}`))
				client := &multiResponseClient{responses: [][]any{
					append(textEvents(firstText), webSearchCallEvents("q")...),
					textEvents(answer),
				}}
				srv := newE2EServerWithWebSearch(t, client, provider)
				defer srv.Close()

				resp := postMessages(t, srv.URL, fmt.Sprintf(
					`{"model":%q,"max_tokens":%d,"stream":%t,"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"web_search_20250305","name":"web_search"}]}`,
					tt.model, tt.maxTokens, stream))
				defer func() { _ = resp.Body.Close() }()
				requireStatus(t, resp, 200)
				body := readAll(t, resp)

				if client.callCount != tt.wantCalls {
					t.Fatalf("upstream calls = %d, want %d:\n%s", client.callCount, tt.wantCalls, body)
				}
				if tt.wantCalls == 2 {
					if got := string(mustJSON(client.payloads[1].AdditionalModelRequestFields)); got != tt.wantFields {
						t.Errorf("second round additionalModelRequestFields = %s, want %s", got, tt.wantFields)
					}
				}
				if got := strings.Count(body, "aaaaaaaaaa") * 10; got != tt.wantLen {
					t.Errorf("text length = %d, want %d", got, tt.wantLen)
				}
				if !strings.Contains(body, `"stop_reason":"`+tt.wantStop+`"`) {
					t.Errorf("want stop_reason %s in:\n%s", tt.wantStop, body)
				}
				if !strings.Contains(body, "https://example.com/hit") {
					t.Errorf("the search result was lost:\n%s", body)
				}
			})
		}
	}
}

// Input the model got wrong comes back to it as a tool error, so it can call the
// tool again.
func TestE2E_ToolSearch_InvalidInputIsReportedToTheModel(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			client := &multiResponseClient{responses: [][]any{
				toolUseEvent("call-1", "ToolSearch", `{"query":1}`),
				textEvents("done"),
			}}
			srv := newE2EServerWithClient(t, client)
			defer srv.Close()

			resp := postMessages(t, srv.URL, strings.Replace(toolSearchStreamingRequest, `"stream":true`, fmt.Sprintf(`"stream":%t`, stream), 1))
			defer func() { _ = resp.Body.Close() }()
			requireStatus(t, resp, 200)
			body := readAll(t, resp)

			if !strings.Contains(body, `"error_code":"invalid_pattern"`) || !strings.Contains(body, "done") {
				t.Errorf("want a tool search error and the answer in:\n%s", body)
			}
			if client.callCount != 2 {
				t.Fatalf("upstream calls = %d, want 2", client.callCount)
			}
			results := client.payloads[1].ConversationState.CurrentMessage.UserInputMessage.UserInputMessageContext.ToolResults
			if len(results) != 1 || results[0].Status != kiroproto.ToolResultStatusError {
				t.Errorf("tool results = %+v, want one error", results)
			}
		})
	}
}

func TestE2E_InvalidMaxTokens(t *testing.T) {
	tests := []struct {
		name       string
		field      string
		wantStatus int
	}{
		{name: "zero", field: `"max_tokens":0,`, wantStatus: 400},
		{name: "negative", field: `"max_tokens":-1,`, wantStatus: 400},
		{name: "positive", field: `"max_tokens":1,`, wantStatus: 200},
		{name: "absent", field: ``, wantStatus: 200},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &capturingClient{events: textEvents("hello")}
			srv := newE2EServer(t, client)
			defer srv.Close()

			resp := postMessages(t, srv.URL, `{"model":"claude-sonnet-5",`+tt.field+`"messages":[{"role":"user","content":"hi"}]}`)
			defer func() { _ = resp.Body.Close() }()
			requireStatus(t, resp, tt.wantStatus)
			if sent := client.captured != nil; sent != (tt.wantStatus == 200) {
				t.Errorf("request sent to Kiro = %t", sent)
			}
			if tt.wantStatus == 400 {
				assertErrorBody(t, readAll(t, resp), "invalid_request_error",
					"max_tokens: must be at least 1. Kiro always generates a reply, so cache pre-warming with 0 is not supported")
			}
		})
	}
}
