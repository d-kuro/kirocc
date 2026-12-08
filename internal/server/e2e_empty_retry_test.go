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
			for _, want := range []string{`"attempt":1`, `"model":"claude-opus-5.5"`, `"effort":`} {
				if !strings.Contains(detected, want) {
					t.Errorf("log lacks %s: %s", want, detected)
				}
			}
			if !strings.Contains(logs.String(), `"stop_reason":"END_TURN"`) {
				t.Errorf("debug capture lacks stop_reason: %s", logs.String())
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
		{mode: "immediate", delay: 300 * time.Millisecond, wantConv: ""},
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
			gap := calls[1].at.Sub(calls[0].at)
			if tt.mode == "immediate" && gap >= tt.delay {
				t.Errorf("immediate retry after %v, want no wait (delay %v must be ignored)", gap, tt.delay)
			}
			if tt.mode != "immediate" && gap < tt.delay {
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

// cancelOnClose cancels a context when the wrapped body is closed.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c cancelOnClose) Close() error {
	c.cancel()
	return c.ReadCloser.Close()
}

func TestE2E_EmptyRetry_CancelDuringDelay(t *testing.T) {
	logs := setupCaptureTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Cancel the client request when the server closes the first (empty)
	// attempt's body, i.e. after it has detected the empty response and right
	// before it enters the retry delay.
	cancelAfterFirst := func() (*kiroclient.Response, error) {
		resp, err := emptyReply()
		resp.Body = cancelOnClose{ReadCloser: resp.Body, cancel: cancel}
		return resp, err
	}
	client := &scriptedRetryClient{script: []func() (*kiroclient.Response, error){cancelAfterFirst, textReply}}
	srv := newEmptyRetryServer(t, client, "delayed", 5*time.Second)
	defer srv.Close()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/messages", strings.NewReader(simpleRequest))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Claude-Code-Session-Id", "test-session")
	start := time.Now()
	if resp, err := http.DefaultClient.Do(req); err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}

	srv.Close() // waits for the handler to return, so its logs are complete
	if elapsed := time.Since(start); elapsed >= 5*time.Second {
		t.Fatalf("handler took %v, want it to stop waiting on cancel", elapsed)
	}
	if calls := client.recorded(); len(calls) != 1 {
		t.Fatalf("calls = %d, want 1 (no retry after the client went away)", len(calls))
	}
	if line := outcomeLog(t, logs.String()); !strings.Contains(line, `"outcome":"canceled"`) {
		t.Errorf("outcome log = %s, want canceled", line)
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
		line := outcomeLog(t, logs.String())
		if !strings.Contains(line, `"outcome":"recovered"`) || !strings.Contains(line, `"retry_mode":"delayed"`) {
			t.Errorf("outcome log = %s, want recovered with mode delayed", line)
		}
		if !strings.Contains(line, `"model":"claude-opus-5.5"`) {
			t.Errorf("outcome log = %s, want the resolved Kiro model", line)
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

var nonRetryableInvalidState = eventsResponse("invalidStateEvent", mustJSON(map[string]string{
	"reason": "MONTHLY_REQUEST_COUNT", "message": "Monthly limit exceeded",
}))

func TestE2E_EmptyRetry_FailedWhenRetryEndsInStreamError(t *testing.T) {
	for _, req := range []struct{ name, body string }{
		{"normal path", simpleRequest},
		{"server-tool loop", toolSearchRequest},
	} {
		t.Run(req.name, func(t *testing.T) {
			logs := setupCaptureTest(t)
			client := &scriptedRetryClient{script: []func() (*kiroclient.Response, error){emptyReply, nonRetryableInvalidState}}
			srv := newEmptyRetryServer(t, client, "delayed", 0)
			defer srv.Close()

			resp := postMessages(t, srv.URL, req.body)
			_ = readAll(t, resp)
			_ = resp.Body.Close()

			if line := outcomeLog(t, logs.String()); !strings.Contains(line, `"outcome":"failed"`) {
				t.Errorf("outcome log = %s, want failed (the retry ended in an error)", line)
			}
		})
	}
}

func TestE2E_EmptyRetry_ServerToolImmediateDoesNotWait(t *testing.T) {
	client := &scriptedRetryClient{script: []func() (*kiroclient.Response, error){emptyReply, textReply}}
	srv := newEmptyRetryServer(t, client, "immediate", 300*time.Millisecond)
	defer srv.Close()

	resp := postMessages(t, srv.URL, toolSearchRequest)
	_ = readAll(t, resp)
	_ = resp.Body.Close()

	calls := client.recorded()
	if len(calls) != 2 {
		t.Fatalf("calls = %d, want 2", len(calls))
	}
	if gap := calls[1].at.Sub(calls[0].at); gap >= 300*time.Millisecond {
		t.Errorf("immediate retry after %v, want no wait", gap)
	}
	if strings.Contains(calls[1].content, "system-reminder") {
		t.Errorf("immediate retry carries the nudge: %q", calls[1].content)
	}
}

func TestE2E_EmptyRetry_ServerToolDetectionLogsDiagnostics(t *testing.T) {
	logs := setupCaptureTest(t)
	withStop := eventsResponse(
		"reasoningContentEvent", mustJSON(map[string]string{"text": "secret plan text"}),
		"metadataEvent", mustJSON(map[string]string{"stopReason": "END_TURN"}),
	)
	client := &scriptedRetryClient{script: []func() (*kiroclient.Response, error){withStop, textReply}}
	srv := newEmptyRetryServer(t, client, "immediate", 0)
	defer srv.Close()

	resp := postMessages(t, srv.URL, toolSearchRequest)
	_ = readAll(t, resp)
	_ = resp.Body.Close()

	var detected string
	for line := range strings.SplitSeq(logs.String(), "\n") {
		if strings.Contains(line, "empty visible end_turn detected in server tool loop") {
			detected = line
			break
		}
	}
	for _, want := range []string{`"upstream_stop_reason":"END_TURN"`, `"thinking_from_tags":false`, `"thinking_chars":16`, `"attempt":1`, `"model":"claude-opus-5.5"`} {
		if !strings.Contains(detected, want) {
			t.Errorf("server-tool detection log lacks %s: %s", want, detected)
		}
	}
	if strings.Contains(detected, "secret plan text") {
		t.Errorf("log leaks reasoning content: %s", detected)
	}
}

func TestE2E_EmptyRetry_NonStreamingOutcome(t *testing.T) {
	upstream500 := func() (*kiroclient.Response, error) {
		return nil, &kiroclient.UpstreamError{Status: http.StatusInternalServerError}
	}
	tests := []struct {
		name        string
		body        string
		second      func() (*kiroclient.Response, error)
		wantOutcome string
	}{
		{"normal path recovered", simpleRequest, textReply, "recovered"},
		{"normal path upstream error", simpleRequest, upstream500, "failed"},
		{"normal path stream error", simpleRequest, nonRetryableInvalidState, "failed"},
		{"server-tool recovered", toolSearchRequest, textReply, "recovered"},
		{"server-tool upstream error", toolSearchRequest, upstream500, "failed"},
		{"server-tool stream error", toolSearchRequest, nonRetryableInvalidState, "failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := setupCaptureTest(t)
			client := &scriptedRetryClient{script: []func() (*kiroclient.Response, error){emptyReply, tt.second}}
			srv := newEmptyRetryServer(t, client, "delayed", 0)
			defer srv.Close()

			body := strings.Replace(tt.body, `"stream":true`, `"stream":false`, 1)
			resp := postMessages(t, srv.URL, body)
			_ = readAll(t, resp)
			_ = resp.Body.Close()

			if line := outcomeLog(t, logs.String()); !strings.Contains(line, `"outcome":"`+tt.wantOutcome+`"`) {
				t.Errorf("outcome log = %s, want %s", line, tt.wantOutcome)
			}
		})
	}
}
