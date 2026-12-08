package kiroclient

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/d-kuro/kirocc/internal/kiroproto"
	tu "github.com/d-kuro/kirocc/internal/testutil"
)

// newTCP4TestServer creates an httptest.Server bound to tcp4 to avoid IPv6 bind failures in sandboxed environments.
func newTCP4TestServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	return tu.NewTCP4TestServer(t, handler)
}

func TestHTTPClient_Success(t *testing.T) {
	srv := newTCP4TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Amz-Target") != amzTarget {
			t.Errorf("X-Amz-Target = %q", r.Header.Get("X-Amz-Target"))
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			t.Error("missing Bearer token")
		}
		if r.Header.Get("Content-Type") != "application/x-amz-json-1.0" {
			t.Errorf("Content-Type = %q", r.Header.Get("Content-Type"))
		}
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("stream-body"))
	}))
	defer srv.Close()

	c := NewHTTPClient(WithBaseURL(srv.URL))
	payload := &kiroproto.Payload{
		ConversationState: kiroproto.ConversationState{
			ChatTriggerType: "MANUAL",
			AgentTaskType:   "vibe",
			CurrentMessage: kiroproto.CurrentMessage{
				UserInputMessage: kiroproto.UserInputMessage{Content: "Hello"},
			},
		},
	}
	resp, err := c.GenerateAssistantResponse(context.Background(), "test-token", payload, "us-east-1")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "stream-body" {
		t.Fatalf("body = %q", body)
	}
}

func TestHTTPClient_CorrectHeaders(t *testing.T) {
	srv := newTCP4TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Amz-Target") != "AmazonCodeWhispererStreamingService.GenerateAssistantResponse" {
			t.Errorf("wrong X-Amz-Target: %q", r.Header.Get("X-Amz-Target"))
		}
		if r.Header.Get("Accept") != "*/*" {
			t.Errorf("wrong Accept: %q", r.Header.Get("Accept"))
		}
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := NewHTTPClient(WithBaseURL(srv.URL))
	payload := &kiroproto.Payload{ConversationState: kiroproto.ConversationState{AgentTaskType: "vibe", ChatTriggerType: "MANUAL", CurrentMessage: kiroproto.CurrentMessage{UserInputMessage: kiroproto.UserInputMessage{Content: "Hi"}}}}
	resp, err := c.GenerateAssistantResponse(context.Background(), "tok", payload, "us-east-1")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
}

func TestHTTPClient_PayloadSerialization(t *testing.T) {
	var captured []byte
	srv := newTCP4TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := NewHTTPClient(WithBaseURL(srv.URL))
	payload := &kiroproto.Payload{
		ConversationState: kiroproto.ConversationState{
			AgentTaskType:   "vibe",
			ChatTriggerType: "MANUAL",
			CurrentMessage:  kiroproto.CurrentMessage{UserInputMessage: kiroproto.UserInputMessage{Content: "Hello", ModelID: "claude-sonnet-4.6", Origin: "AI_EDITOR"}},
		},
		ProfileARN: "arn:test",
	}
	resp, err := c.GenerateAssistantResponse(context.Background(), "tok", payload, "us-east-1")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	var m map[string]any
	if err := json.Unmarshal(captured, &m); err != nil {
		t.Fatal(err)
	}
	cs := m["conversationState"].(map[string]any)
	if cs["agentTaskType"] != "vibe" {
		t.Fatalf("agentTaskType = %v", cs["agentTaskType"])
	}
}

func TestHTTPClient_Retry403_WithRefresh(t *testing.T) {
	var callCount atomic.Int32
	srv := newTCP4TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := callCount.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.Header.Get("Authorization") != "Bearer new-token" {
			t.Errorf("expected new token, got %q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	c := NewHTTPClient(
		WithBaseURL(srv.URL),
		WithTokenRefresher(func(ctx context.Context) (string, error) {
			return "new-token", nil
		}),
	)
	payload := &kiroproto.Payload{ConversationState: kiroproto.ConversationState{AgentTaskType: "vibe", ChatTriggerType: "MANUAL", CurrentMessage: kiroproto.CurrentMessage{UserInputMessage: kiroproto.UserInputMessage{Content: "Hi"}}}}
	resp, err := c.GenerateAssistantResponse(context.Background(), "old-token", payload, "us-east-1")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if callCount.Load() != 2 {
		t.Fatalf("expected 2 calls, got %d", callCount.Load())
	}
}

func TestHTTPClient_Retry429(t *testing.T) {
	var callCount atomic.Int32
	srv := newTCP4TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := callCount.Add(1)
		if n <= 2 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte("rate limited"))
			return
		}
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	c := NewHTTPClient(WithBaseURL(srv.URL))
	c.httpClient.Timeout = 30 * time.Second
	payload := &kiroproto.Payload{ConversationState: kiroproto.ConversationState{AgentTaskType: "vibe", ChatTriggerType: "MANUAL", CurrentMessage: kiroproto.CurrentMessage{UserInputMessage: kiroproto.UserInputMessage{Content: "Hi"}}}}
	resp, err := c.GenerateAssistantResponse(context.Background(), "tok", payload, "us-east-1")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if callCount.Load() != 3 {
		t.Fatalf("expected 3 calls, got %d", callCount.Load())
	}
}

func TestHTTPClient_403_NoRefresher(t *testing.T) {
	srv := newTCP4TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	c := NewHTTPClient(WithBaseURL(srv.URL))
	payload := &kiroproto.Payload{ConversationState: kiroproto.ConversationState{AgentTaskType: "vibe", ChatTriggerType: "MANUAL", CurrentMessage: kiroproto.CurrentMessage{UserInputMessage: kiroproto.UserInputMessage{Content: "Hi"}}}}
	_, err := c.GenerateAssistantResponse(context.Background(), "tok", payload, "us-east-1")
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "403") {
		t.Fatalf("error = %v", err)
	}
}

func TestHTTPClient_400_NoRetry(t *testing.T) {
	var callCount atomic.Int32
	srv := newTCP4TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("bad request"))
	}))
	defer srv.Close()

	c := NewHTTPClient(WithBaseURL(srv.URL))
	payload := &kiroproto.Payload{ConversationState: kiroproto.ConversationState{AgentTaskType: "vibe", ChatTriggerType: "MANUAL", CurrentMessage: kiroproto.CurrentMessage{UserInputMessage: kiroproto.UserInputMessage{Content: "Hi"}}}}
	_, err := c.GenerateAssistantResponse(context.Background(), "tok", payload, "us-east-1")
	if err == nil {
		t.Fatal("expected error")
	}
	if callCount.Load() != 1 {
		t.Fatalf("400 should not retry, got %d calls", callCount.Load())
	}
}

// TestUserAgent_Documents2100 pins the exact User-Agent and x-amz-user-agent
// values emitted for kiro-cli 2.10.0, captured from real traffic
// (_docs/capture/v2.10.0/, GAR seq 08). It guards against silent version drift —
// the strings have no other compile-time guard.
func TestUserAgent_Documents2100(t *testing.T) {
	const (
		wantUA    = "aws-sdk-rust/1.3.15 ua/2.1 api/codewhispererstreaming/0.1.17593 os/macos lang/rust/1.92.0 md/appVersion-2.10.0 app/AmazonQ-For-CLI"
		wantAmzUA = "aws-sdk-rust/1.3.15 ua/2.1 api/codewhispererstreaming/0.1.17593 os/macos lang/rust/1.92.0 m/F app/AmazonQ-For-CLI"
	)
	var gotUA, gotAmzUA string
	srv := newTCP4TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		gotAmzUA = r.Header.Get("x-amz-user-agent")
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := NewHTTPClient(WithBaseURL(srv.URL))
	payload := &kiroproto.Payload{ConversationState: kiroproto.ConversationState{AgentTaskType: "vibe", ChatTriggerType: "MANUAL", CurrentMessage: kiroproto.CurrentMessage{UserInputMessage: kiroproto.UserInputMessage{Content: "Hi"}}}}
	resp, err := c.GenerateAssistantResponse(context.Background(), "tok", payload, "us-east-1")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	if gotUA != wantUA {
		t.Errorf("User-Agent =\n  %q\nwant\n  %q", gotUA, wantUA)
	}
	if gotAmzUA != wantAmzUA {
		t.Errorf("x-amz-user-agent =\n  %q\nwant\n  %q", gotAmzUA, wantAmzUA)
	}
}

// TestAmzSdkRequestHeader verifies the amz-sdk-request header reports the real
// max retry count (max=3, matching kiro-cli 2.10.0) on the first attempt.
func TestAmzSdkRequestHeader(t *testing.T) {
	var got string
	srv := newTCP4TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("amz-sdk-request")
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := NewHTTPClient(WithBaseURL(srv.URL))
	payload := &kiroproto.Payload{ConversationState: kiroproto.ConversationState{AgentTaskType: "vibe", ChatTriggerType: "MANUAL", CurrentMessage: kiroproto.CurrentMessage{UserInputMessage: kiroproto.UserInputMessage{Content: "Hi"}}}}
	resp, err := c.GenerateAssistantResponse(context.Background(), "tok", payload, "us-east-1")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	if want := "attempt=1; max=3"; got != want {
		t.Errorf("amz-sdk-request = %q, want %q", got, want)
	}
}

// TestAmzSdkRequestHeader_ConsistentAcrossRetries verifies that the attempt
// counter never exceeds the advertised max: when every attempt fails with a
// retryable error, the total number of requests equals the header's max (3) and
// the final attempt sends "attempt=3; max=3" — not "attempt=4; max=3".
func TestAmzSdkRequestHeader_ConsistentAcrossRetries(t *testing.T) {
	var headers []string
	srv := newTCP4TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers = append(headers, r.Header.Get("amz-sdk-request"))
		w.WriteHeader(http.StatusTooManyRequests) // always retryable
		_, _ = w.Write([]byte("rate limited"))
	}))
	defer srv.Close()

	c := NewHTTPClient(WithBaseURL(srv.URL))
	c.httpClient.Timeout = 30 * time.Second
	payload := &kiroproto.Payload{ConversationState: kiroproto.ConversationState{AgentTaskType: "vibe", ChatTriggerType: "MANUAL", CurrentMessage: kiroproto.CurrentMessage{UserInputMessage: kiroproto.UserInputMessage{Content: "Hi"}}}}
	_, err := c.GenerateAssistantResponse(context.Background(), "tok", payload, "us-east-1")
	if err == nil {
		t.Fatal("expected error after exhausting retries")
	}

	want := []string{"attempt=1; max=3", "attempt=2; max=3", "attempt=3; max=3"}
	if len(headers) != len(want) {
		t.Fatalf("total attempts = %d (%v), want %d", len(headers), headers, len(want))
	}
	for i := range want {
		if headers[i] != want[i] {
			t.Errorf("attempt %d header = %q, want %q", i+1, headers[i], want[i])
		}
	}
}

func TestHTTPClient_EndpointURL(t *testing.T) {
	tests := []struct {
		name           string
		baseURL        string
		regionOverride string
		region         string
		want           string
	}{
		{"region-based", "", "", "us-west-2", "https://runtime.us-west-2.kiro.dev/"},
		{"override", "http://localhost:8080", "", "us-west-2", "http://localhost:8080"},
		{"region override wins over credential region", "", "eu-central-1", "ap-southeast-1", "https://runtime.eu-central-1.kiro.dev/"},
		{"region override applies when credential region is empty", "", "us-east-1", "", "https://runtime.us-east-1.kiro.dev/"},
		{"base URL wins over region override", "http://localhost:8080", "eu-central-1", "us-west-2", "http://localhost:8080"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var opts []HTTPClientOption
			if tt.baseURL != "" {
				opts = append(opts, WithBaseURL(tt.baseURL))
			}
			if tt.regionOverride != "" {
				opts = append(opts, WithRegion(tt.regionOverride))
			}
			c := NewHTTPClient(opts...)
			if got := c.endpointURL(tt.region); got != tt.want {
				t.Errorf("endpointURL(%q) = %q, want %q", tt.region, got, tt.want)
			}
		})
	}
}

func TestHTTPClient_EffectiveRegion(t *testing.T) {
	tests := []struct {
		name           string
		regionOverride string
		region         string
		want           string
	}{
		{"no override passes through", "", "us-west-2", "us-west-2"},
		{"override replaces", "eu-central-1", "us-west-2", "eu-central-1"},
		{"empty override with empty region", "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var opts []HTTPClientOption
			if tt.regionOverride != "" {
				opts = append(opts, WithRegion(tt.regionOverride))
			}
			if got := NewHTTPClient(opts...).effectiveRegion(tt.region); got != tt.want {
				t.Errorf("effectiveRegion(%q) = %q, want %q", tt.region, got, tt.want)
			}
		})
	}
}

func TestBackoffDelay_Values(t *testing.T) {
	cases := []struct {
		attempt int
		base    time.Duration
	}{
		{0, 1 * time.Second},
		{1, 2 * time.Second},
		{2, 4 * time.Second},
	}
	for _, tc := range cases {
		// Run multiple times to account for jitter.
		for range 20 {
			got := backoffDelay(tc.attempt)
			lo := tc.base * 3 / 4 // -25%
			hi := tc.base * 5 / 4 // +25%
			if got < lo || got > hi {
				t.Errorf("backoffDelay(%d) = %v, want in [%v, %v]", tc.attempt, got, lo, hi)
			}
		}
	}
}

func TestReadLimitedBody_Truncates(t *testing.T) {
	big := strings.Repeat("x", 2000)
	got := readLimitedBody(io.NopCloser(strings.NewReader(big)), 1024)
	if len(got) > 1024 {
		t.Fatalf("expected ≤1024 bytes, got %d", len(got))
	}
}

func TestHTTPClient_NoGlobalTimeout(t *testing.T) {
	// Client.Timeout must be 0 (no timeout) so that long-running streaming
	// responses are not cut off. Timeouts should be context-based.
	c := NewHTTPClient()
	if c.httpClient.Timeout != 0 {
		t.Fatalf("httpClient.Timeout = %v, want 0 (context-based)", c.httpClient.Timeout)
	}
}

func TestHTTPClient_ContextTimeout(t *testing.T) {
	// Verify that context cancellation properly stops the request.
	srv := newTCP4TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(5 * time.Second) // Simulate slow response
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := NewHTTPClient(WithBaseURL(srv.URL))
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	payload := &kiroproto.Payload{ConversationState: kiroproto.ConversationState{AgentTaskType: "vibe", ChatTriggerType: "MANUAL", CurrentMessage: kiroproto.CurrentMessage{UserInputMessage: kiroproto.UserInputMessage{Content: "Hi"}}}}
	_, err := c.GenerateAssistantResponse(ctx, "tok", payload, "us-east-1")
	if err == nil {
		t.Fatal("expected error from context timeout")
	}
}

// TestHTTPClient_NonEventStreamContentType verifies that a 200 response with a
// non-eventstream Content-Type (e.g. application/json error envelope returned
// by Kiro under throttling or internal errors) is surfaced as an error instead
// of being passed to the frame parser, which would otherwise fail with a
// confusing "reading prelude" message.
func TestHTTPClient_NonEventStreamContentType(t *testing.T) {
	srv := newTCP4TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"__type":"ThrottlingException","message":"Rate exceeded"}`))
	}))
	defer srv.Close()

	c := NewHTTPClient(WithBaseURL(srv.URL))
	payload := &kiroproto.Payload{ConversationState: kiroproto.ConversationState{AgentTaskType: "vibe", ChatTriggerType: "MANUAL", CurrentMessage: kiroproto.CurrentMessage{UserInputMessage: kiroproto.UserInputMessage{Content: "Hi"}}}}
	_, err := c.GenerateAssistantResponse(context.Background(), "tok", payload, "us-east-1")
	if err == nil {
		t.Fatal("expected error for non-eventstream Content-Type")
	}

	var ue *UpstreamError
	if !errors.As(err, &ue) {
		t.Fatalf("expected *UpstreamError, got %T: %v", err, err)
	}
	if ue.Status != http.StatusOK {
		t.Errorf("Status = %d, want %d", ue.Status, http.StatusOK)
	}
	if ue.ContentType != "application/json" {
		t.Errorf("ContentType = %q, want %q", ue.ContentType, "application/json")
	}
	if ue.Exception != "ThrottlingException" {
		t.Errorf("Exception = %q, want %q", ue.Exception, "ThrottlingException")
	}
	if !strings.Contains(ue.Body, "Rate exceeded") {
		t.Errorf("Body should contain upstream message, got %q", ue.Body)
	}
}

// TestHTTPClient_NonEventStreamThrottlingRetries verifies that a 200 response
// with an AWS-style ThrottlingException JSON body triggers retry rather than
// failing immediately.
func TestHTTPClient_NonEventStreamThrottlingRetries(t *testing.T) {
	var callCount atomic.Int32
	srv := newTCP4TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := callCount.Add(1)
		if n <= 2 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"__type":"ThrottlingException","message":"Rate exceeded"}`))
			return
		}
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	c := NewHTTPClient(WithBaseURL(srv.URL))
	payload := &kiroproto.Payload{ConversationState: kiroproto.ConversationState{AgentTaskType: "vibe", ChatTriggerType: "MANUAL", CurrentMessage: kiroproto.CurrentMessage{UserInputMessage: kiroproto.UserInputMessage{Content: "Hi"}}}}
	resp, err := c.GenerateAssistantResponse(context.Background(), "tok", payload, "us-east-1")
	if err != nil {
		t.Fatalf("unexpected error after retry: %v", err)
	}
	_ = resp.Body.Close()
	if callCount.Load() != 3 {
		t.Fatalf("expected 3 calls after 2 throttles, got %d", callCount.Load())
	}
}

func TestParseAWSExceptionType(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"throttling", `{"__type":"ThrottlingException","message":"..."}`, "ThrottlingException"},
		{"shape prefix", `{"__type":"com.amazon.coral.service#ThrottlingException"}`, "ThrottlingException"},
		{"type field", `{"type":"InternalServerException"}`, "InternalServerException"},
		{"code field", `{"code":"ServiceUnavailableException"}`, "ServiceUnavailableException"},
		{"empty", ``, ""},
		{"invalid", `not json`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseAWSExceptionType(tc.body)
			if got != tc.want {
				t.Errorf("parseAWSExceptionType(%q) = %q, want %q", tc.body, got, tc.want)
			}
		})
	}
}

func TestIsRetryableAWSException(t *testing.T) {
	retryable := []string{
		"ThrottlingException",
		"TooManyRequestsException",
		"ServiceUnavailableException",
		"InternalServerException",
		"InternalFailureException",
		"InternalServerError",
	}
	for _, e := range retryable {
		if !isRetryableAWSException(e) {
			t.Errorf("%q should be retryable", e)
		}
	}
	nonRetryable := []string{"", "ValidationException", "AccessDeniedException", "ResourceNotFoundException"}
	for _, e := range nonRetryable {
		if isRetryableAWSException(e) {
			t.Errorf("%q should NOT be retryable", e)
		}
	}
}

func TestIsEventStreamContentType(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"application/vnd.amazon.eventstream", true},
		{"application/vnd.amazon.eventstream; charset=utf-8", true},
		{"application/vnd.amazon.eventstream;charset=utf-8", true},
		{"Application/VND.Amazon.EventStream", true},
		{"application/json", false},
		{"application/json; charset=utf-8", false},
		{"", false},
		{"text/plain", false},
		{"application/vnd.amazon.eventstreamx", false}, // no separator
	}
	for _, tc := range cases {
		if got := isEventStreamContentType(tc.in); got != tc.want {
			t.Errorf("isEventStreamContentType(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// TestUpstreamError_429 verifies that 429 errors return *UpstreamError.
func TestUpstreamError_429(t *testing.T) {
	srv := newTCP4TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"message":"slow down"}`))
	}))
	defer srv.Close()

	c := NewHTTPClient(WithBaseURL(srv.URL))
	payload := &kiroproto.Payload{ConversationState: kiroproto.ConversationState{AgentTaskType: "vibe", ChatTriggerType: "MANUAL", CurrentMessage: kiroproto.CurrentMessage{UserInputMessage: kiroproto.UserInputMessage{Content: "Hi"}}}}
	_, err := c.GenerateAssistantResponse(context.Background(), "tok", payload, "us-east-1")
	if err == nil {
		t.Fatal("expected error")
	}

	var ue *UpstreamError
	if !errors.As(err, &ue) {
		t.Fatalf("expected *UpstreamError, got %T: %v", err, err)
	}
	if ue.Status != http.StatusTooManyRequests {
		t.Errorf("Status = %d, want %d", ue.Status, http.StatusTooManyRequests)
	}
	if !strings.Contains(ue.Body, "slow down") {
		t.Errorf("Body = %q, want to contain %q", ue.Body, "slow down")
	}
}

// TestUpstreamError_ValidationDetails verifies that the AWS error reason and
// message of a 400 response are kept on the UpstreamError.
func TestUpstreamError_ValidationDetails(t *testing.T) {
	srv := newTCP4TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-amz-json-1.0")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"__type":"com.amazon.kiro.runtimeservice#ValidationException","message":"Invalid model ID.","reason":"INVALID_MODEL_ID"}`))
	}))
	defer srv.Close()

	c := NewHTTPClient(WithBaseURL(srv.URL))
	payload := &kiroproto.Payload{ConversationState: kiroproto.ConversationState{AgentTaskType: "vibe", ChatTriggerType: "MANUAL", CurrentMessage: kiroproto.CurrentMessage{UserInputMessage: kiroproto.UserInputMessage{Content: "Hi"}}}}
	_, err := c.GenerateAssistantResponse(context.Background(), "tok", payload, "us-east-1")

	var ue *UpstreamError
	if !errors.As(err, &ue) {
		t.Fatalf("expected *UpstreamError, got %T: %v", err, err)
	}
	if ue.Reason != "INVALID_MODEL_ID" {
		t.Errorf("Reason = %q, want %q", ue.Reason, "INVALID_MODEL_ID")
	}
	if ue.Message != "Invalid model ID." {
		t.Errorf("Message = %q, want %q", ue.Message, "Invalid model ID.")
	}
}

// TestUpstreamError_429RetryAfter verifies that the Retry-After header of the
// final 429 response is kept on the UpstreamError.
func TestUpstreamError_429RetryAfter(t *testing.T) {
	srv := newTCP4TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"__type":"ThrottlingException","message":"Too many requests"}`))
	}))
	defer srv.Close()

	c := NewHTTPClient(WithBaseURL(srv.URL))
	payload := &kiroproto.Payload{ConversationState: kiroproto.ConversationState{AgentTaskType: "vibe", ChatTriggerType: "MANUAL", CurrentMessage: kiroproto.CurrentMessage{UserInputMessage: kiroproto.UserInputMessage{Content: "Hi"}}}}
	_, err := c.GenerateAssistantResponse(context.Background(), "tok", payload, "us-east-1")

	var ue *UpstreamError
	if !errors.As(err, &ue) {
		t.Fatalf("expected *UpstreamError, got %T: %v", err, err)
	}
	if ue.RetryAfter != "7" {
		t.Errorf("RetryAfter = %q, want %q", ue.RetryAfter, "7")
	}
	if ue.Message != "Too many requests" {
		t.Errorf("Message = %q, want %q", ue.Message, "Too many requests")
	}
}

// TestUpstreamError_400 verifies that 400 errors return *UpstreamError.
func TestUpstreamError_400(t *testing.T) {
	srv := newTCP4TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("bad request body"))
	}))
	defer srv.Close()

	c := NewHTTPClient(WithBaseURL(srv.URL))
	payload := &kiroproto.Payload{ConversationState: kiroproto.ConversationState{AgentTaskType: "vibe", ChatTriggerType: "MANUAL", CurrentMessage: kiroproto.CurrentMessage{UserInputMessage: kiroproto.UserInputMessage{Content: "Hi"}}}}
	_, err := c.GenerateAssistantResponse(context.Background(), "tok", payload, "us-east-1")
	if err == nil {
		t.Fatal("expected error")
	}

	var ue *UpstreamError
	if !errors.As(err, &ue) {
		t.Fatalf("expected *UpstreamError, got %T: %v", err, err)
	}
	if ue.Status != http.StatusBadRequest {
		t.Errorf("Status = %d, want %d", ue.Status, http.StatusBadRequest)
	}
	if ue.Body != "bad request body" {
		t.Errorf("Body = %q, want %q", ue.Body, "bad request body")
	}
}

// TestUpstreamError_XAmznErrorTypeHeader verifies that X-Amzn-ErrorType header
// is used as fallback when __type is absent from the body.
func TestUpstreamError_XAmznErrorTypeHeader(t *testing.T) {
	srv := newTCP4TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Amzn-ErrorType", "ValidationException:http://example.com")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"message":"invalid"}`))
	}))
	defer srv.Close()

	c := NewHTTPClient(WithBaseURL(srv.URL))
	payload := &kiroproto.Payload{ConversationState: kiroproto.ConversationState{AgentTaskType: "vibe", ChatTriggerType: "MANUAL", CurrentMessage: kiroproto.CurrentMessage{UserInputMessage: kiroproto.UserInputMessage{Content: "Hi"}}}}
	_, err := c.GenerateAssistantResponse(context.Background(), "tok", payload, "us-east-1")
	if err == nil {
		t.Fatal("expected error")
	}

	var ue *UpstreamError
	if !errors.As(err, &ue) {
		t.Fatalf("expected *UpstreamError, got %T: %v", err, err)
	}
	if ue.Exception != "ValidationException" {
		t.Errorf("Exception = %q, want %q", ue.Exception, "ValidationException")
	}
}

// TestHTTPClient_BodyReadIdleTimeout verifies that when the Kiro API returns
// 200 with eventstream headers but then stops sending data, the idle watchdog
// fires and surfaces an error through ParseStream.
func TestHTTPClient_BodyReadIdleTimeout(t *testing.T) {
	srv := newTCP4TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		w.WriteHeader(http.StatusOK)
		// Flush headers, then hang — never send body bytes.
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done() // hold connection until test client disconnects
	}))
	defer srv.Close()

	c := NewHTTPClient(
		WithBaseURL(srv.URL),
		WithBodyReadIdleTimeout(50*time.Millisecond),
	)
	payload := &kiroproto.Payload{ConversationState: kiroproto.ConversationState{AgentTaskType: "vibe", ChatTriggerType: "MANUAL", CurrentMessage: kiroproto.CurrentMessage{UserInputMessage: kiroproto.UserInputMessage{Content: "Hi"}}}}
	resp, err := c.GenerateAssistantResponse(context.Background(), "tok", payload, "us-east-1")
	if err != nil {
		t.Fatalf("GenerateAssistantResponse should succeed (200), got error: %v", err)
	}

	// Feed the body through ParseStream — the real production path.
	// ParseStream uses bufio.Reader + io.ReadFull internally.
	parseErr := kiroproto.ParseStream(context.Background(), resp.Body, func(e kiroproto.Event) bool {
		t.Errorf("unexpected event: %+v", e)
		return true
	})
	_ = resp.Body.Close()

	if parseErr == nil {
		t.Fatal("expected ParseStream to fail with idle timeout, got nil")
	}
	if !errors.Is(parseErr, ErrBodyReadIdle) {
		t.Fatalf("expected ErrBodyReadIdle, got: %v", parseErr)
	}
}

func TestNormalizeAWSExceptionType(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"empty", "", ""},
		{"plain", "ThrottlingException", "ThrottlingException"},
		{"hash prefix", "com.amazon.coral.service#ThrottlingException", "ThrottlingException"},
		{"colon suffix", "ValidationException:http://example.com", "ValidationException"},
		{"both hash and colon", "ns#ThrottlingException:hostname", "ThrottlingException"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := normalizeAWSExceptionType(tc.in)
			if got != tc.want {
				t.Errorf("normalizeAWSExceptionType(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestRetryWait_ContextCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := retryWait(ctx, 1*time.Second)
	if err == nil {
		t.Fatal("expected context error")
	}
}
