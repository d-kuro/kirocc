package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/d-kuro/kirocc/internal/auth"
	"github.com/d-kuro/kirocc/internal/kiroclient"
	"github.com/d-kuro/kirocc/internal/kiroproto"
)

func readAll(t *testing.T, resp *http.Response) string {
	t.Helper()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestE2E_EmptyVisibleEndTurn_LogsDiagnostics(t *testing.T) {
	logs := setupCaptureTest(t)
	client := &multiResponseClient{responses: [][]any{{
		"reasoningContentEvent", mustJSON(map[string]string{"text": "secret plan text"}),
		"metadataEvent", mustJSON(map[string]string{"stopReason": "END_TURN"}),
	}}}
	srv := newE2EServerWithClient(t, client)
	defer srv.Close()

	for _, stream := range []string{"true", "false"} {
		t.Run("stream="+stream, func(t *testing.T) {
			logs.Reset()
			resp := postMessages(t, srv.URL, `{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}],"stream":`+stream+`}`)
			_ = resp.Body.Close()

			var detected string
			for line := range strings.SplitSeq(logs.String(), "\n") {
				if strings.Contains(line, "empty visible end_turn detected") {
					detected = line
					break
				}
			}
			if detected == "" {
				t.Fatalf("no empty visible end_turn log: %s", logs.String())
			}
			if !strings.Contains(detected, `"upstream_stop_reason":"END_TURN"`) {
				t.Errorf("log lacks upstream_stop_reason: %s", detected)
			}
			if !strings.Contains(detected, `"thinking_from_tags":false`) {
				t.Errorf("log lacks thinking_from_tags: %s", detected)
			}
			if strings.Contains(detected, "secret plan text") {
				t.Errorf("log leaks reasoning content: %s", detected)
			}
		})
	}
}

const wantEmptyRetryNudge = "<system-reminder>Your previous reply to this message ended without any visible text or tool call. Reply now: write your answer to the user as text, or call the next tool.</system-reminder>"

// recordedCall snapshots what one upstream call carried. The retry mutates the
// payload in place, so values are copied at call time.
type recordedCall struct {
	conversationID string
	content        string
	at             time.Time
}

// scriptedRetryClient answers successive calls from a script and records each call.
type scriptedRetryClient struct {
	mu     sync.Mutex
	script []func() (*kiroclient.Response, error)
	calls  []recordedCall
}

func (c *scriptedRetryClient) GenerateAssistantResponse(_ context.Context, _ string, payload *kiroproto.Payload, _ string) (*kiroclient.Response, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, recordedCall{
		conversationID: payload.ConversationState.ConversationID,
		content:        payload.ConversationState.CurrentMessage.UserInputMessage.Content,
		at:             time.Now(),
	})
	idx := min(len(c.calls)-1, len(c.script)-1)
	return c.script[idx]()
}

func (c *scriptedRetryClient) recorded() []recordedCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.calls)
}

func eventsResponse(events ...any) func() (*kiroclient.Response, error) {
	return func() (*kiroclient.Response, error) {
		return &kiroclient.Response{StatusCode: http.StatusOK, Body: buildEventStream(events...), Header: http.Header{}}, nil
	}
}

var (
	emptyReply = eventsResponse("reasoningContentEvent", mustJSON(map[string]string{"text": "thinking only"}))
	textReply  = eventsResponse("assistantResponseEvent", mustJSON(map[string]string{"content": "visible answer"}))
)

func newEmptyRetryServer(t *testing.T, client kiroclient.Client, mode string, delay time.Duration) *httptest.Server {
	t.Helper()
	mgr := &mockAuthManager{creds: &auth.Credentials{AccessToken: "test-token", ProfileARN: "arn:test", Region: "us-east-1"}}
	s := New(mgr, "", client, WithEmptyRetry(mode, delay))
	return newTCP4TestServer(t, s.Handler())
}

func outcomeLog(t *testing.T, logs string) string {
	t.Helper()
	for line := range strings.SplitSeq(logs, "\n") {
		if strings.Contains(line, "empty response retry outcome") {
			return line
		}
	}
	t.Fatalf("no empty response retry outcome log: %s", logs)
	return ""
}

const simpleRequest = `{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}],"stream":true}`

func TestE2E_EmptyRetry_Modes(t *testing.T) {
	tests := []struct {
		mode      string
		delay     time.Duration
		wantConv  string
		wantNudge bool
	}{
		{mode: "immediate", wantConv: ""},
		{mode: "delayed", delay: 30 * time.Millisecond, wantConv: "test-session"},
		{mode: "nudge", delay: 30 * time.Millisecond, wantConv: "test-session", wantNudge: true},
	}
	for _, tt := range tests {
		t.Run(tt.mode, func(t *testing.T) {
			logs := setupCaptureTest(t)
			client := &scriptedRetryClient{script: []func() (*kiroclient.Response, error){emptyReply, textReply}}
			srv := newEmptyRetryServer(t, client, tt.mode, tt.delay)
			defer srv.Close()

			resp := postMessages(t, srv.URL, simpleRequest)
			body := readAll(t, resp)
			_ = resp.Body.Close()

			if resp.StatusCode != http.StatusOK || !strings.Contains(body, "visible answer") {
				t.Fatalf("status = %d, body = %s; want 200 with the retried answer", resp.StatusCode, body)
			}
			calls := client.recorded()
			if len(calls) != 2 {
				t.Fatalf("calls = %d, want 2", len(calls))
			}
			if calls[0].conversationID != "test-session" || strings.Contains(calls[0].content, "system-reminder") {
				t.Errorf("first call = %+v, want the session conversation ID and no nudge", calls[0])
			}
			if calls[1].conversationID != tt.wantConv {
				t.Errorf("retry conversationId = %q, want %q", calls[1].conversationID, tt.wantConv)
			}
			if got := strings.HasSuffix(calls[1].content, wantEmptyRetryNudge); got != tt.wantNudge {
				t.Errorf("retry content = %q, nudge = %v, want %v", calls[1].content, got, tt.wantNudge)
			}
			if gap := calls[1].at.Sub(calls[0].at); gap < tt.delay {
				t.Errorf("retry after %v, want at least %v", gap, tt.delay)
			}
			line := outcomeLog(t, logs.String())
			if !strings.Contains(line, `"outcome":"recovered"`) || !strings.Contains(line, `"retry_mode":"`+tt.mode+`"`) {
				t.Errorf("outcome log = %s, want recovered with mode %s", line, tt.mode)
			}
		})
	}
}

func TestE2E_EmptyRetry_NudgeOnToolResultOnlyMessage(t *testing.T) {
	client := &scriptedRetryClient{script: []func() (*kiroclient.Response, error){emptyReply, textReply}}
	srv := newEmptyRetryServer(t, client, "nudge", 0)
	defer srv.Close()

	resp := postMessages(t, srv.URL, `{"model":"claude-opus-5-5","stream":true,"messages":[
		{"role":"user","content":"read it"},
		{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Read","input":{"path":"a"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"file body"}]}],
		"tools":[{"name":"Read","description":"Read a file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}]}`)
	_ = readAll(t, resp)
	_ = resp.Body.Close()

	calls := client.recorded()
	if len(calls) != 2 {
		t.Fatalf("calls = %d, want 2", len(calls))
	}
	if calls[1].content != wantEmptyRetryNudge {
		t.Fatalf("retry content = %q, want exactly the nudge", calls[1].content)
	}
}

func TestE2E_EmptyRetry_Failed(t *testing.T) {
	tests := []struct {
		name   string
		second func() (*kiroclient.Response, error)
	}{
		{name: "empty twice", second: emptyReply},
		{name: "empty then upstream error", second: func() (*kiroclient.Response, error) {
			return nil, &kiroclient.UpstreamError{Status: http.StatusInternalServerError}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := setupCaptureTest(t)
			client := &scriptedRetryClient{script: []func() (*kiroclient.Response, error){emptyReply, tt.second}}
			srv := newEmptyRetryServer(t, client, "delayed", 0)
			defer srv.Close()

			resp := postMessages(t, srv.URL, simpleRequest)
			_ = readAll(t, resp)
			_ = resp.Body.Close()

			if resp.StatusCode != http.StatusBadGateway {
				t.Fatalf("status = %d, want 502 (retryable by the client)", resp.StatusCode)
			}
			line := outcomeLog(t, logs.String())
			if !strings.Contains(line, `"outcome":"failed"`) {
				t.Errorf("outcome log = %s, want failed", line)
			}
		})
	}
}

func TestE2E_EmptyRetry_InvalidStateKeepsClearingConversation(t *testing.T) {
	invalidState := eventsResponse("invalidStateEvent", mustJSON(map[string]string{
		"reason": "CONTENT_LENGTH_EXCEEDS_THRESHOLD", "message": "too long",
	}))
	client := &scriptedRetryClient{script: []func() (*kiroclient.Response, error){invalidState, textReply}}
	srv := newEmptyRetryServer(t, client, "nudge", 30*time.Millisecond)
	defer srv.Close()

	resp := postMessages(t, srv.URL, simpleRequest)
	_ = readAll(t, resp)
	_ = resp.Body.Close()

	calls := client.recorded()
	if len(calls) != 2 {
		t.Fatalf("calls = %d, want 2", len(calls))
	}
	if calls[1].conversationID != "" || strings.Contains(calls[1].content, "system-reminder") {
		t.Fatalf("invalid-state retry = %+v, want cleared conversation ID and no nudge", calls[1])
	}
}

func TestE2E_EmptyRetry_CancelDuringDelay(t *testing.T) {
	client := &scriptedRetryClient{script: []func() (*kiroclient.Response, error){emptyReply, textReply}}
	srv := newEmptyRetryServer(t, client, "delayed", time.Second)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/messages", strings.NewReader(simpleRequest))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Claude-Code-Session-Id", "test-session")
	if resp, err := http.DefaultClient.Do(req); err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}

	time.Sleep(1200 * time.Millisecond)
	if calls := client.recorded(); len(calls) != 1 {
		t.Fatalf("calls = %d, want 1 (no retry after the client went away)", len(calls))
	}
}

const toolSearchRequest = `{
	"model":"claude-opus-5-5",
	"max_tokens":64,
	"stream":true,
	"messages":[{"role":"user","content":"find a read tool"}],
	"tools":[
		{"type":"tool_search_tool_regex_20251119","name":"tool_search_tool_regex"},
		{"name":"Read","description":"Read a file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}},"defer_loading":true}
	]
}`

var toolSearchReply = eventsResponse("toolUseEvent", mustJSON(map[string]any{
	"name": "ToolSearch", "toolUseId": "tool-search-1", "input": `{"query":"Read"}`, "stop": true,
}))

func TestE2E_EmptyRetry_ServerTool(t *testing.T) {
	t.Run("delayed waits and recovers", func(t *testing.T) {
		logs := setupCaptureTest(t)
		client := &scriptedRetryClient{script: []func() (*kiroclient.Response, error){emptyReply, textReply}}
		srv := newEmptyRetryServer(t, client, "delayed", 30*time.Millisecond)
		defer srv.Close()

		resp := postMessages(t, srv.URL, toolSearchRequest)
		body := readAll(t, resp)
		_ = resp.Body.Close()

		if !strings.Contains(body, "visible answer") {
			t.Fatalf("body = %s, want the retried answer", body)
		}
		calls := client.recorded()
		if len(calls) != 2 {
			t.Fatalf("calls = %d, want 2", len(calls))
		}
		if gap := calls[1].at.Sub(calls[0].at); gap < 30*time.Millisecond {
			t.Errorf("retry after %v, want at least 30ms", gap)
		}
		if strings.Contains(calls[1].content, "system-reminder") {
			t.Errorf("delayed retry carries the nudge: %q", calls[1].content)
		}
		if line := outcomeLog(t, logs.String()); !strings.Contains(line, `"outcome":"recovered"`) || !strings.Contains(line, `"retry_mode":"delayed"`) {
			t.Errorf("outcome log = %s, want recovered with mode delayed", line)
		}
	})

	t.Run("nudge only on the first round of the retry", func(t *testing.T) {
		client := &scriptedRetryClient{script: []func() (*kiroclient.Response, error){emptyReply, toolSearchReply, textReply}}
		srv := newEmptyRetryServer(t, client, "nudge", 0)
		defer srv.Close()

		resp := postMessages(t, srv.URL, toolSearchRequest)
		_ = readAll(t, resp)
		_ = resp.Body.Close()

		calls := client.recorded()
		if len(calls) != 3 {
			t.Fatalf("calls = %d, want 3 (empty, retry round 1, retry round 2)", len(calls))
		}
		if strings.Contains(calls[0].content, "system-reminder") {
			t.Errorf("first attempt carries the nudge: %q", calls[0].content)
		}
		if !strings.HasSuffix(calls[1].content, wantEmptyRetryNudge) {
			t.Errorf("retry round 1 content = %q, want the nudge at the end", calls[1].content)
		}
		if strings.Contains(calls[2].content, "system-reminder") {
			t.Errorf("retry round 2 carries the nudge: %q", calls[2].content)
		}
	})

	t.Run("empty twice fails", func(t *testing.T) {
		logs := setupCaptureTest(t)
		client := &scriptedRetryClient{script: []func() (*kiroclient.Response, error){emptyReply, emptyReply}}
		srv := newEmptyRetryServer(t, client, "delayed", 0)
		defer srv.Close()

		resp := postMessages(t, srv.URL, toolSearchRequest)
		_ = readAll(t, resp)
		_ = resp.Body.Close()

		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502", resp.StatusCode)
		}
		if line := outcomeLog(t, logs.String()); !strings.Contains(line, `"outcome":"failed"`) {
			t.Errorf("outcome log = %s, want failed", line)
		}
	})
}

func TestE2E_EmptyRetry_ServerToolUpstreamErrorIsFailed(t *testing.T) {
	logs := setupCaptureTest(t)
	upstreamErr := func() (*kiroclient.Response, error) {
		return nil, &kiroclient.UpstreamError{Status: http.StatusInternalServerError}
	}
	client := &scriptedRetryClient{script: []func() (*kiroclient.Response, error){emptyReply, upstreamErr}}
	srv := newEmptyRetryServer(t, client, "delayed", 0)
	defer srv.Close()

	resp := postMessages(t, srv.URL, toolSearchRequest)
	_ = readAll(t, resp)
	_ = resp.Body.Close()

	if line := outcomeLog(t, logs.String()); !strings.Contains(line, `"outcome":"failed"`) {
		t.Errorf("outcome log = %s, want failed", line)
	}
}
