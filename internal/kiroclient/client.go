package kiroclient

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/d-kuro/kirocc/internal/kiroproto"
	"github.com/d-kuro/kirocc/internal/logging"
	"github.com/d-kuro/kirocc/internal/tracing"
	"github.com/google/uuid"
)

const (
	amzTarget = "KiroRuntimeService.GenerateAssistantResponse"
	// maxAttempts is the total number of request attempts (initial + retries).
	// The amz-sdk-request and x-amzn-kiro-attempt headers advertise it, so the
	// loop count and the headers stay consistent.
	maxAttempts    = 3
	baseRetryDelay = 1 * time.Second
)

// User-Agent components, pinned to the kiro-cli release we emulate. When
// targeting a new release, also check amzTarget here and in kirocatalog, and the
// x-amzn-kiro-* headers. TestUserAgent_MatchesKiroCLI pins the assembled strings.
const (
	appVersion   = "3.14.0"
	kasVersion   = "0.66.182"
	awsSDK       = "aws-sdk-js/1.0.0"
	uaClientInfo = "KiroCLI/" + appVersion + " KAS/" + kasVersion + " os/macos md/appVersion-" + appVersion + " app/AmazonQ-For-CLI acp-client/kiro-cli-non-interactive"

	userAgentValue    = awsSDK + " ua/2.1 os/darwin#27.3.0 lang/js md/nodejs#22.23.4 api/kiroruntime#1.0.0 m/N " + uaClientInfo
	amzUserAgentValue = awsSDK + " " + uaClientInfo
)

// Client is the interface for calling the Kiro API.
type Client interface {
	GenerateAssistantResponse(ctx context.Context, token string, payload *kiroproto.Payload, region string) (*Response, error)
}

// Response wraps the HTTP response from the Kiro API.
type Response struct {
	StatusCode   int
	Body         io.ReadCloser
	Header       http.Header
	PromptTokens int // pre-counted from serialized payload via tiktoken
}

// TokenRefresher is called when a 403 is received to get a fresh token.
type TokenRefresher func(ctx context.Context) (newToken string, err error)

// ErrBodyReadIdle is returned when the Kiro response body has not produced
// any data within the configured idle timeout. This guards against silent
// hangs where the server sends eventstream headers but never delivers frames.
var ErrBodyReadIdle = errors.New("kiroclient: body read idle timeout")

const defaultBodyReadIdleTimeout = 180 * time.Second

// DefaultResponseHeaderTimeout is the default wait for Kiro's response headers.
const DefaultResponseHeaderTimeout = 30 * time.Second

// HTTPClient is the production implementation of Client.
type HTTPClient struct {
	httpClient     *http.Client
	baseURL        string // override for tests; empty = use region-based URL
	region         string // pins the endpoint region; empty = use the per-call region
	otel           bool
	otelBodyLimit  int
	tokenRefresher TokenRefresher
	countTokens    func(*kiroproto.Payload) (int, error) // nil = skip token counting
	bodyReadIdle   time.Duration                         // idle timeout for response body reads; 0 = use default
	apiKeyAuth     bool                                  // send TokenType: API_KEY with the bearer
	headerTimeout  time.Duration                         // wait for response headers; 0 = no limit
}

// HTTPClientOption configures an HTTPClient.
type HTTPClientOption func(*HTTPClient)

// WithBaseURL sets a custom base URL (for testing).
func WithBaseURL(url string) HTTPClientOption {
	return func(c *HTTPClient) { c.baseURL = url }
}

// WithRegion pins the region used to build the Kiro API endpoint, overriding
// the per-call region that comes from the credential. Needed because the
// credential's region is a sign-in region, not necessarily a region with a
// runtime endpoint: kiro-cli stores its own login region in the token, and
// resolving it produces a hostname that does not exist for users who signed in
// outside Kiro's serving regions. An empty value leaves the per-call region in
// effect.
func WithRegion(region string) HTTPClientOption {
	return func(c *HTTPClient) { c.region = region }
}

// WithTokenRefresher sets the token refresh callback for 403 retry.
func WithTokenRefresher(fn TokenRefresher) HTTPClientOption {
	return func(c *HTTPClient) { c.tokenRefresher = fn }
}

// WithAPIKeyAuth marks the bearer credential as a Kiro API key rather than an
// OAuth access token, which the API distinguishes by a TokenType header. Set
// once at construction because the credential source is fixed for the process
// lifetime; this keeps it off the Client interface and out of every call site.
//
// Without the header the API treats the bearer as an OAuth token and rejects
// the call with "profileArn is required for this request" — an API key has no
// profile ARN to give.
func WithAPIKeyAuth() HTTPClientOption {
	return func(c *HTTPClient) { c.apiKeyAuth = true }
}

// WithTokenCounter sets a function to count prompt tokens from the payload.
func WithTokenCounter(fn func(*kiroproto.Payload) (int, error)) HTTPClientOption {
	return func(c *HTTPClient) { c.countTokens = fn }
}

// WithBodyReadIdleTimeout sets the idle read deadline applied to the
// response body of a successful 200 eventstream response. If no byte is
// read within the given duration, the body Read returns ErrBodyReadIdle.
//
// NOTE: The idle reader calls Close() to unblock a pending Read. This is
// guaranteed to work for net/http.Response.Body but is NOT a general
// guarantee for arbitrary io.ReadCloser implementations.
func WithBodyReadIdleTimeout(d time.Duration) HTTPClientOption {
	return func(c *HTTPClient) { c.bodyReadIdle = d }
}

// WithResponseHeaderTimeout sets how long to wait for response headers after
// the request is written. 0 disables the limit.
func WithResponseHeaderTimeout(d time.Duration) HTTPClientOption {
	return func(c *HTTPClient) { c.headerTimeout = d }
}

// WithOTel enables OpenTelemetry tracing on outgoing requests.
func WithOTel(bodyLimit int) HTTPClientOption {
	return func(c *HTTPClient) {
		c.otel = true
		c.otelBodyLimit = bodyLimit
	}
}

// NewHTTPClient creates a new HTTPClient.
func NewHTTPClient(opts ...HTTPClientOption) *HTTPClient {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = 100
	transport.MaxIdleConnsPerHost = 10
	transport.IdleConnTimeout = 90 * time.Second

	c := &HTTPClient{headerTimeout: DefaultResponseHeaderTimeout}
	for _, opt := range opts {
		opt(c)
	}
	transport.ResponseHeaderTimeout = c.headerTimeout

	var rt http.RoundTripper = transport
	if c.otel {
		rt = tracing.WrapTransport(transport, c.otelBodyLimit)
	}
	c.httpClient = &http.Client{Transport: rt}
	return c
}

func (c *HTTPClient) bodyReadIdleTimeout() time.Duration {
	if c.bodyReadIdle > 0 {
		return c.bodyReadIdle
	}
	return defaultBodyReadIdleTimeout
}

// idleReader moved to idle_reader.go.

func (c *HTTPClient) recordError(ctx context.Context, err error) {
	if c.otel {
		tracing.RecordError(ctx, err)
	}
}

// effectiveRegion returns the region actually used for the endpoint: the pinned
// override when set, otherwise the region supplied by the caller.
func (c *HTTPClient) effectiveRegion(region string) string {
	if c.region != "" {
		return c.region
	}
	return region
}

func (c *HTTPClient) endpointURL(region string) string {
	if c.baseURL != "" {
		return c.baseURL
	}
	return fmt.Sprintf("https://runtime.%s.kiro.dev/", c.effectiveRegion(region))
}

// reasonThinkingSignatureInvalid is the reason of the 400 that rejects a request
// for replayed thinking whose signature Kiro did not issue.
const reasonThinkingSignatureInvalid = "THINKING_SIGNATURE_INVALID"

// GenerateAssistantResponse sends a request to the Kiro API with retry logic.
// When Kiro rejects the signature of replayed thinking it asks once more without
// the thinking, as Kiro CLI does: the conversation stays usable, and the model
// only loses its earlier reasoning.
func (c *HTTPClient) GenerateAssistantResponse(ctx context.Context, token string, payload *kiroproto.Payload, region string) (*Response, error) {
	resp, err := c.generate(ctx, token, payload, region)
	if ue, ok := errors.AsType[*UpstreamError](err); ok && ue.Reason == reasonThinkingSignatureInvalid {
		_, short := logging.TraceIDs(ctx)
		slog.WarnContext(ctx, "kiro: thinking signature rejected, retrying without thinking", "trace_id", short)
		return c.generate(ctx, token, withoutReasoning(payload), region)
	}
	return resp, err
}

// withoutReasoning returns a copy of the payload whose history carries no
// reasoning.
func withoutReasoning(p *kiroproto.Payload) *kiroproto.Payload {
	out := *p
	out.ConversationState.History = slices.Clone(p.ConversationState.History)
	for i, entry := range out.ConversationState.History {
		if entry.AssistantResponseMessage == nil {
			continue
		}
		msg := *entry.AssistantResponseMessage
		msg.ReasoningContent = nil
		out.ConversationState.History[i].AssistantResponseMessage = &msg
	}
	return &out
}

// generate sends one payload, retrying transient failures.
func (c *HTTPClient) generate(ctx context.Context, token string, payload *kiroproto.Payload, region string) (*Response, error) {
	endpoint := c.endpointURL(region)

	if c.otel {
		var span trace.Span
		ctx, span = tracing.Tracer().Start(ctx, "kiro.GenerateAssistantResponse")
		defer span.End()
		span.SetAttributes(
			attribute.String("kiro.region", c.effectiveRegion(region)),
			attribute.String("kiro.endpoint", endpoint),
		)
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal payload: %w", err)
	}

	var promptTokens int
	if c.countTokens != nil {
		n, err := c.countTokens(payload)
		if err != nil {
			slog.Debug("tokencount: failed to count prompt tokens", "err", err)
		} else {
			promptTokens = n
		}
	}

	currentToken := token
	invocationID := uuid.New().String()
	traceID, short := logging.TraceIDs(ctx)

	for attempt := range maxAttempts {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("create request: %w", err)
		}

		req.Header.Set("Authorization", "Bearer "+currentToken)
		if c.apiKeyAuth {
			// Canonical spelling in Kiro's own client is "TokenType"; the header
			// name is case-insensitive on the wire.
			req.Header.Set("TokenType", "API_KEY")
		}
		req.Header.Set("Content-Type", "application/x-amz-json-1.0")
		req.Header.Set("Accept", "*/*")
		req.Header.Set("X-Amz-Target", amzTarget)
		req.Header.Set("User-Agent", userAgentValue)
		req.Header.Set("x-amz-user-agent", amzUserAgentValue)
		// Keep the user's prompts and code out of Kiro's service improvement data.
		req.Header.Set("x-amzn-codewhisperer-optout", "true")
		req.Header.Set("amz-sdk-invocation-id", invocationID)
		req.Header.Set("amz-sdk-request", fmt.Sprintf("attempt=%d; max=%d", attempt+1, maxAttempts))
		req.Header.Set("x-amzn-kiro-attempt", fmt.Sprintf("%d;max=%d", attempt+1, maxAttempts))
		req.Header.Set("x-amzn-kiro-fallback", "0;max=0")

		slog.DebugContext(ctx, "kiro request headers",
			"trace_id", traceID,
			"session_id", logging.SessionIDFromContext(ctx),
			"headers", logging.SafeHeaders{H: req.Header},
		)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			if attempt < maxAttempts-1 {
				delay := backoffDelay(attempt)
				slog.WarnContext(ctx, "kiro: request error, retrying",
					"trace_id", short, "attempt", attempt+1, "max", maxAttempts,
					"delay", delay, "err", err)
				if waitErr := retryWait(ctx, delay); waitErr != nil {
					return nil, waitErr
				}
				continue
			}
			c.recordError(ctx, err)
			return nil, fmt.Errorf("do request: %w", err)
		}

		switch {
		case resp.StatusCode == http.StatusOK:
			slog.DebugContext(ctx, "kiro response headers",
				"trace_id", traceID,
				"session_id", logging.SessionIDFromContext(ctx),
				"status", resp.StatusCode,
				"headers", logging.SafeHeaders{H: resp.Header},
			)
			// Kiro sometimes returns 200 with Content-Type application/json
			// (AWS exception envelope such as ThrottlingException or
			// InternalServerException) instead of the expected
			// application/vnd.amazon.eventstream. Detect and surface that
			// explicitly — otherwise the eventstream parser reads a
			// non-framed body and eventually errors with a confusing
			// "reading prelude" message, masking the real upstream error.
			if ct := resp.Header.Get("Content-Type"); !isEventStreamContentType(ct) {
				errBody := readLimitedBody(resp.Body, upstreamBodyLimit)
				exType := resolveAWSException(errBody, resp.Header)
				// Retry transient AWS exceptions (throttling / internal / 5xx-equivalent)
				// even though the HTTP status is 200.
				if attempt < maxAttempts-1 && isRetryableAWSException(exType) {
					delay := backoffDelay(attempt)
					slog.WarnContext(ctx, "kiro: 200 with non-eventstream exception, retrying",
						"trace_id", short, "content_type", ct, "exception", exType,
						"attempt", attempt+1, "max", maxAttempts,
						"delay", delay, "body", errBody)
					if waitErr := retryWait(ctx, delay); waitErr != nil {
						return nil, waitErr
					}
					continue
				}
				ue := newUpstreamError(resp.StatusCode, resp.Header, errBody)
				c.recordError(ctx, ue)
				return nil, ue
			}
			body := io.ReadCloser(&idleReader{rc: resp.Body, idle: c.bodyReadIdleTimeout()})
			return &Response{
				StatusCode:   resp.StatusCode,
				Body:         body,
				Header:       resp.Header,
				PromptTokens: promptTokens,
			}, nil

		case resp.StatusCode == http.StatusForbidden:
			_ = resp.Body.Close()
			if attempt < maxAttempts-1 && c.tokenRefresher != nil {
				newToken, err := c.tokenRefresher(ctx)
				if err != nil {
					slog.WarnContext(ctx, "kiro: token refresh failed",
						"trace_id", short, "err", err)
				} else {
					currentToken = newToken
					slog.InfoContext(ctx, "kiro: 403 received, token refreshed",
						"trace_id", short, "attempt", attempt+1, "max", maxAttempts)
					continue
				}
			}
			ue := &UpstreamError{Status: resp.StatusCode, ContentType: resp.Header.Get("Content-Type")}
			c.recordError(ctx, ue)
			return nil, ue

		case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
			errBody := readLimitedBody(resp.Body, upstreamBodyLimit)
			if attempt < maxAttempts-1 {
				delay := backoffDelay(attempt)
				slog.WarnContext(ctx, "kiro: upstream error, retrying",
					"trace_id", short, "status", resp.StatusCode,
					"attempt", attempt+1, "max", maxAttempts,
					"delay", delay, "body", errBody)
				if waitErr := retryWait(ctx, delay); waitErr != nil {
					return nil, waitErr
				}
				continue
			}
			ue := newUpstreamError(resp.StatusCode, resp.Header, errBody)
			ue.RetryAfter = resp.Header.Get("Retry-After")
			c.recordError(ctx, ue)
			return nil, ue

		default:
			errBody := readLimitedBody(resp.Body, upstreamBodyLimit)
			ue := newUpstreamError(resp.StatusCode, resp.Header, errBody)
			c.recordError(ctx, ue)
			return nil, ue
		}
	}

	err = fmt.Errorf("kiro api: max retries exceeded")
	c.recordError(ctx, err)
	return nil, err
}
