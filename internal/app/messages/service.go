package messages

import (
	"context"
	"log/slog"
	"time"

	"github.com/d-kuro/kirocc/internal/auth"
	"github.com/d-kuro/kirocc/internal/config"
	"github.com/d-kuro/kirocc/internal/kiroclient"
	"github.com/d-kuro/kirocc/internal/kiroproto"
	"github.com/d-kuro/kirocc/internal/websearch"
)

// TokenGetter loads valid upstream credentials for a request.
type TokenGetter interface {
	GetToken(ctx context.Context) (*auth.Credentials, error)
}

// Service owns message execution and token counting flows.
type Service struct {
	auth              TokenGetter
	client            kiroclient.Client
	captureEnabled    bool
	keepAliveInterval time.Duration
	maxRequestBody    int64
	emptyRetry        emptyRetryPolicy
	// webSearch runs the searches for an emulated web_search_20250305 tool.
	// Nil disables the emulation, in which case a request carrying that tool is
	// refused rather than answered without the search.
	webSearch           websearch.Provider
	webSearchMaxResults int
}

// emptyRetryPolicy decides how a thinking-only (empty visible) response is
// retried. The zero value is the immediate mode.
type emptyRetryPolicy struct {
	mode  string
	delay time.Duration
}

// emptyRetryNudge is appended to the current message in nudge mode, so the
// retried turn asks the model for a visible reply.
const emptyRetryNudge = "<system-reminder>Your previous reply to this message ended without any visible text or tool call. Reply now: write your answer to the user as text, or call the next tool.</system-reminder>"

// prepare readies payload for the retry of an empty response. Immediate mode
// clears the conversation ID and retries at once. Delayed and nudge modes keep
// the conversation ID and wait p.delay first, as a client re-send does; nudge
// also appends emptyRetryNudge. Returns ctx.Err() if ctx ends during the wait.
func (p emptyRetryPolicy) prepare(ctx context.Context, payload *kiroproto.Payload) error {
	if p.mode != config.EmptyRetryDelayed && p.mode != config.EmptyRetryNudge {
		payload.ConversationState.ConversationID = ""
		return nil
	}
	if err := p.wait(ctx); err != nil {
		return err
	}
	if p.mode == config.EmptyRetryNudge {
		appendNudge(&payload.ConversationState.CurrentMessage.UserInputMessage)
	}
	return nil
}

// wait blocks for p.delay or until ctx ends.
func (p emptyRetryPolicy) wait(ctx context.Context) error {
	if p.delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(p.delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// appendNudge adds emptyRetryNudge to the end of msg's content.
func appendNudge(msg *kiroproto.UserInputMessage) {
	if msg.Content == "" {
		msg.Content = emptyRetryNudge
		return
	}
	msg.Content += "\n\n" + emptyRetryNudge
}

// modeName returns the effective retry mode for logs.
func (p emptyRetryPolicy) modeName() string {
	if p.mode == "" {
		return config.EmptyRetryImmediate
	}
	return p.mode
}

// logOutcome records whether the retry of an empty response produced a usable
// reply, so retry modes can be compared on real traffic.
func (p emptyRetryPolicy) logOutcome(ctx context.Context, short, model string, thinking, recovered bool) {
	outcome := "failed"
	if recovered {
		outcome = "recovered"
	}
	slog.InfoContext(ctx, "empty response retry outcome",
		"trace_id", short,
		"outcome", outcome,
		"retry_mode", p.modeName(),
		"delay", p.delay,
		"model", model,
		"thinking", thinking,
	)
}

// Option configures a Service.
type Option func(*Service)

// WithCapture enables recording of full upstream request/response bodies on
// failure for debugging. Defaults to disabled; callers should enable it only
// when debug logging is on.
func WithCapture(enabled bool) Option {
	return func(s *Service) { s.captureEnabled = enabled }
}

// WithWebSearch enables in-proxy emulation of the web_search_20250305 server
// tool through the given provider. A nil provider leaves it disabled.
func WithWebSearch(provider websearch.Provider, maxResults int) Option {
	return func(s *Service) {
		s.webSearch = provider
		s.webSearchMaxResults = maxResults
	}
}

// WithKeepAliveInterval sets the idle interval for SSE keep-alive comments.
// A zero duration disables the heartbeat.
func WithKeepAliveInterval(interval time.Duration) Option {
	return func(s *Service) { s.keepAliveInterval = interval }
}

// WithEmptyRetry sets how a thinking-only (empty visible) response is retried:
// config.EmptyRetryImmediate (default), EmptyRetryDelayed or EmptyRetryNudge,
// with delay applied before the retry in the last two modes.
func WithEmptyRetry(mode string, delay time.Duration) Option {
	return func(s *Service) { s.emptyRetry = emptyRetryPolicy{mode: mode, delay: delay} }
}

// WithMaxRequestBody caps the client request body in bytes. Zero disables the
// cap. Defaults to config.DefaultMaxRequestBody when the option is omitted.
func WithMaxRequestBody(limit int64) Option {
	return func(s *Service) { s.maxRequestBody = limit }
}

// New constructs a message service.
func New(authMgr TokenGetter, client kiroclient.Client, opts ...Option) *Service {
	s := &Service{
		auth:           authMgr,
		client:         client,
		maxRequestBody: config.DefaultMaxRequestBody,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}
