package server

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/d-kuro/kirocc/internal/kiroclient"
	"github.com/d-kuro/kirocc/internal/kiroproto"
)

var invalidModelErr = &kiroclient.UpstreamError{
	Status:  http.StatusBadRequest,
	Reason:  "INVALID_MODEL_ID",
	Message: "Invalid model ID. Please select a different model to continue.",
}

const wantInvalidModelMessage = `model "claude-haiku-4-5" is not available for this Kiro account or organization`

// toolSearchThenErrorClient answers the first call with a ToolSearch tool
// use, so the server-tool loop streams semantic output, and fails the second
// call with err.
type toolSearchThenErrorClient struct {
	err   error
	calls int
}

func (c *toolSearchThenErrorClient) GenerateAssistantResponse(context.Context, string, *kiroproto.Payload, string) (*kiroclient.Response, error) {
	c.calls++
	if c.calls > 1 {
		return nil, c.err
	}
	body := buildEventStream("toolUseEvent", mustJSON(map[string]any{
		"name": "ToolSearch", "toolUseId": "tool-search-1", "input": `{"query":"Read"}`, "stop": true,
	}))
	return &kiroclient.Response{StatusCode: http.StatusOK, Body: body, Header: http.Header{}}, nil
}

func assertErrorBody(t *testing.T, body, wantType, wantMessage string) {
	t.Helper()
	var payload struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(body)), &payload); err != nil {
		t.Fatalf("unmarshal %q: %v", body, err)
	}
	if payload.Error.Type != wantType {
		t.Errorf("error.type = %q, want %q", payload.Error.Type, wantType)
	}
	if payload.Error.Message != wantMessage {
		t.Errorf("error.message = %q, want %q", payload.Error.Message, wantMessage)
	}
}

func readAll(t *testing.T, resp *http.Response) string {
	t.Helper()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestE2E_UpstreamInvalidModel_NonStreaming(t *testing.T) {
	srv := newE2EServerWithClient(t, &errorClient{err: invalidModelErr})
	defer srv.Close()

	resp := postMessages(t, srv.URL, `{"model":"claude-haiku-4-5","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
	assertErrorBody(t, readAll(t, resp), "invalid_request_error", wantInvalidModelMessage)
}

func TestE2E_UpstreamInvalidModel_Streaming(t *testing.T) {
	srv := newE2EServerWithClient(t, &errorClient{err: invalidModelErr})
	defer srv.Close()

	resp := postMessages(t, srv.URL, `{"model":"claude-haiku-4-5","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
	assertErrorBody(t, readAll(t, resp), "invalid_request_error", wantInvalidModelMessage)
}

func TestE2E_UpstreamRateLimit_RetryAfter(t *testing.T) {
	srv := newE2EServerWithClient(t, &errorClient{err: &kiroclient.UpstreamError{
		Status: http.StatusTooManyRequests, Message: "Too many requests", RetryAfter: "7",
	}})
	defer srv.Close()

	requests := map[string]string{
		"messages":    `{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"hi"}],"stream":true}`,
		"server tool": toolSearchStreamingRequest,
	}
	for name, streaming := range requests {
		for _, stream := range []string{"true", "false"} {
			t.Run(name+" stream="+stream, func(t *testing.T) {
				resp := postMessages(t, srv.URL, strings.Replace(streaming, `"stream":true`, `"stream":`+stream, 1))
				defer func() { _ = resp.Body.Close() }()

				if resp.StatusCode != http.StatusTooManyRequests {
					t.Fatalf("status = %d, want 429", resp.StatusCode)
				}
				if got := resp.Header.Get("Retry-After"); got != "7" {
					t.Errorf("Retry-After = %q, want %q", got, "7")
				}
				assertErrorBody(t, readAll(t, resp), "rate_limit_error", "Too many requests")
			})
		}
	}
}

func TestE2E_UpstreamInvalidModel_ServerTool(t *testing.T) {
	srv := newE2EServerWithClient(t, &errorClient{err: invalidModelErr})
	defer srv.Close()

	for _, stream := range []string{"true", "false"} {
		t.Run("stream="+stream, func(t *testing.T) {
			body := strings.Replace(toolSearchStreamingRequest, `"stream":true`, `"stream":`+stream, 1)
			body = strings.Replace(body, `"claude-sonnet-4-6"`, `"claude-haiku-4-5"`, 1)
			resp := postMessages(t, srv.URL, body)
			defer func() { _ = resp.Body.Close() }()

			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", resp.StatusCode)
			}
			assertErrorBody(t, readAll(t, resp), "invalid_request_error", wantInvalidModelMessage)
		})
	}
}

func TestE2E_UpstreamError_AfterStreamStarted(t *testing.T) {
	srv := newE2EServerWithClient(t, &toolSearchThenErrorClient{err: invalidModelErr})
	defer srv.Close()

	body := strings.Replace(toolSearchStreamingRequest, `"claude-sonnet-4-6"`, `"claude-haiku-4-5"`, 1)
	resp := postMessages(t, srv.URL, body)
	defer func() { _ = resp.Body.Close() }()
	got := readAll(t, resp)

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (round 1 already streamed); body = %s", resp.StatusCode, got)
	}
	if !strings.Contains(got, "tool_search_tool_result") {
		t.Fatalf("round 1 output missing: %s", got)
	}
	if !strings.Contains(got, "event: error") || !strings.Contains(got, `"type":"invalid_request_error"`) {
		t.Fatalf("want an SSE error event of type invalid_request_error, got: %s", got)
	}
	if !strings.Contains(got, strings.ReplaceAll(wantInvalidModelMessage, `"`, `\"`)) {
		t.Fatalf("SSE error event does not name the model: %s", got)
	}
}

func TestE2E_UpstreamTransientExceptionIn200_StaysRetryable(t *testing.T) {
	srv := newE2EServerWithClient(t, &errorClient{err: &kiroclient.UpstreamError{
		Status: http.StatusOK, Exception: "ThrottlingException", Message: "Rate exceeded",
	}})
	defer srv.Close()

	resp := postMessages(t, srv.URL, `{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}
	assertErrorBody(t, readAll(t, resp), "api_error", "upstream API error")
}
