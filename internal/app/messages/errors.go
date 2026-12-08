package messages

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/d-kuro/kirocc/internal/httpx"
	"github.com/d-kuro/kirocc/internal/kiroclient"
)

// Re-exports of httpx error type constants so in-package callers stay concise.
const (
	errTypeInvalidRequest = httpx.ErrTypeInvalidRequest
	errTypeAPI            = httpx.ErrTypeAPI
	ErrTypeAuthentication = httpx.ErrTypeAuthentication
	errTypeStreamError    = httpx.ErrTypeStream
)

// retryableInvalidStateReasons are invalidStateEvent reasons that can be resolved
// by clearing the conversation ID and retrying.
var retryableInvalidStateReasons = map[string]struct{}{
	"CONTENT_LENGTH_EXCEEDS_THRESHOLD": {},
	"INVALID_CONVERSATION_STATE":       {},
	"STALE_CONVERSATION":               {},
}

type upstreamErrorClassification struct {
	retryReason string
	final       streamFinalError
}

type streamFinalError struct {
	status      int
	jsonType    string
	jsonMessage string
	sseType     string
	sseMessage  string
}

func newStreamFinalError(status int, errType, message string) streamFinalError {
	return streamFinalError{
		status:      status,
		jsonType:    errType,
		jsonMessage: message,
		sseType:     errType,
		sseMessage:  message,
	}
}

// classifyUpstreamError separates upstream event classification from response
// writing so streaming callers can choose JSON or SSE based on session state.
func classifyUpstreamError(isException bool, invalidReason, upstreamMessage string) upstreamErrorClassification {
	if isException {
		final := newStreamFinalError(http.StatusBadGateway, errTypeAPI, "upstream exception")
		if upstreamMessage != "" {
			final.sseMessage = upstreamMessage
		}
		return upstreamErrorClassification{final: final}
	}
	final := newStreamFinalError(
		http.StatusBadRequest,
		errTypeInvalidRequest,
		"invalid state: request rejected by upstream",
	)
	final.sseType = "invalid_state"
	if upstreamMessage != "" {
		final.sseMessage = upstreamMessage
	}
	classification := upstreamErrorClassification{
		final: final,
	}
	if _, ok := retryableInvalidStateReasons[invalidReason]; ok {
		classification.retryReason = invalidReason
	}
	return classification
}

// maxUpstreamMessageRunes caps the Kiro error message forwarded to the client.
const maxUpstreamMessageRunes = 300

// upstreamCallError translates an error returned by GenerateAssistantResponse
// into the error sent to the client, so a definitive Kiro rejection (invalid
// model, bad request, auth) is not reported as a retryable 502. Only the AWS
// "message" field is forwarded, never the raw body. The second return value is
// the Retry-After value to send with a 429, or "".
func upstreamCallError(err error, requestedModel string) (streamFinalError, string) {
	ue, ok := errors.AsType[*kiroclient.UpstreamError](err)
	if !ok || ue.Status >= http.StatusInternalServerError {
		return newStreamFinalError(http.StatusBadGateway, errTypeAPI, "upstream API error"), ""
	}
	switch ue.Status {
	case http.StatusUnauthorized:
		return newStreamFinalError(http.StatusUnauthorized, ErrTypeAuthentication, "upstream authentication failed"), ""
	case http.StatusForbidden:
		return newStreamFinalError(http.StatusForbidden, httpx.ErrTypePermission, "upstream denied access"), ""
	case http.StatusTooManyRequests:
		msg := upstreamMessage(ue.Message, "upstream rate limit exceeded")
		return newStreamFinalError(http.StatusTooManyRequests, httpx.ErrTypeRateLimit, msg), ue.RetryAfter
	}
	if ue.Reason == "INVALID_MODEL_ID" {
		msg := fmt.Sprintf("model %q is not available for this Kiro account or organization", requestedModel)
		return newStreamFinalError(http.StatusBadRequest, errTypeInvalidRequest, msg), ""
	}
	msg := upstreamMessage(ue.Message, "upstream rejected the request")
	return newStreamFinalError(http.StatusBadRequest, errTypeInvalidRequest, msg), ""
}

// writeUpstreamCallError writes a translated upstream error as a JSON response,
// with the Retry-After header when Kiro sent one for a 429.
func writeUpstreamCallError(w http.ResponseWriter, final streamFinalError, retryAfter string) {
	if retryAfter != "" {
		w.Header().Set("Retry-After", retryAfter)
	}
	httpx.WriteError(w, final.status, final.jsonType, final.jsonMessage)
}

// upstreamMessage returns the Kiro message capped at maxUpstreamMessageRunes,
// or fallback when Kiro sent none.
func upstreamMessage(message, fallback string) string {
	if message == "" {
		return fallback
	}
	if runes := []rune(message); len(runes) > maxUpstreamMessageRunes {
		return string(runes[:maxUpstreamMessageRunes])
	}
	return message
}

// logUpstreamError logs a "kiro api error" with structured attributes when the
// error is an *UpstreamError. Falls back to plain err logging otherwise.
func logUpstreamError(ctx context.Context, short string, err error, extra ...any) {
	attrs := []any{"trace_id", short, "err", err}
	attrs = append(attrs, extra...)
	if ue, ok := errors.AsType[*kiroclient.UpstreamError](err); ok {
		attrs = append(attrs,
			"status", ue.Status,
			"content_type", ue.ContentType,
			"exception", ue.Exception,
			"body", ue.Body,
		)
	}
	slog.ErrorContext(ctx, "kiro api error", attrs...)
}
