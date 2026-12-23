package messages

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/d-kuro/kirocc/internal/kiroclient"
	"github.com/d-kuro/kirocc/internal/kiroproto"
)

func TestUpstreamCallError(t *testing.T) {
	documents := []kiroproto.Document{{Name: "document", Format: "pdf"}}
	payloadWithCurrentDocument := kiroproto.Payload{ConversationState: kiroproto.ConversationState{
		CurrentMessage: kiroproto.CurrentMessage{UserInputMessage: kiroproto.UserInputMessage{Documents: documents}},
	}}
	payloadWithHistoryDocument := kiroproto.Payload{ConversationState: kiroproto.ConversationState{History: []kiroproto.HistoryEntry{
		{AssistantResponseMessage: &kiroproto.AssistantResponseMessage{}},
		{UserInputMessage: &kiroproto.UserInputMessage{Documents: documents}},
	}}}
	longMessage := strings.Repeat("x", 400)
	tests := []struct {
		name           string
		err            error
		payload        kiroproto.Payload
		wantStatus     int
		wantType       string
		wantMessage    string
		wantRetryAfter string
	}{
		{
			name:        "invalid model ID names the requested model",
			err:         &kiroclient.UpstreamError{Status: 400, Reason: "INVALID_MODEL_ID", Message: "Invalid model ID."},
			wantStatus:  http.StatusBadRequest,
			wantType:    "invalid_request_error",
			wantMessage: `model "claude-x-1" is not available for this Kiro account or organization`,
		},
		{
			name:        "other validation error keeps the Kiro message",
			err:         &kiroclient.UpstreamError{Status: 400, Message: "bad field"},
			wantStatus:  http.StatusBadRequest,
			wantType:    "invalid_request_error",
			wantMessage: "bad field",
		},
		{
			name:        "validation error without message",
			err:         &kiroclient.UpstreamError{Status: 400, Body: "<html>nope</html>"},
			wantStatus:  http.StatusBadRequest,
			wantType:    "invalid_request_error",
			wantMessage: "upstream rejected the request",
		},
		{
			name:        "401 is an authentication error",
			err:         &kiroclient.UpstreamError{Status: 401},
			wantStatus:  http.StatusUnauthorized,
			wantType:    "authentication_error",
			wantMessage: "upstream authentication failed",
		},
		{
			name:        "403 without body is a permission error",
			err:         &kiroclient.UpstreamError{Status: 403},
			wantStatus:  http.StatusForbidden,
			wantType:    "permission_error",
			wantMessage: "upstream denied access",
		},
		{
			name:           "429 keeps Retry-After",
			err:            &kiroclient.UpstreamError{Status: 429, Message: "Too many requests", RetryAfter: "7"},
			wantStatus:     http.StatusTooManyRequests,
			wantType:       "rate_limit_error",
			wantMessage:    "Too many requests",
			wantRetryAfter: "7",
		},
		{
			name:        "429 without message",
			err:         &kiroclient.UpstreamError{Status: 429},
			wantStatus:  http.StatusTooManyRequests,
			wantType:    "rate_limit_error",
			wantMessage: "upstream rate limit exceeded",
		},
		{
			name:        "other 4xx is an invalid request",
			err:         &kiroclient.UpstreamError{Status: 404},
			wantStatus:  http.StatusBadRequest,
			wantType:    "invalid_request_error",
			wantMessage: "upstream rejected the request",
		},
		{
			name:        "500 stays a retryable api error",
			err:         &kiroclient.UpstreamError{Status: 500, Message: "boom", RetryAfter: "3"},
			wantStatus:  http.StatusBadGateway,
			wantType:    "api_error",
			wantMessage: "upstream API error",
		},
		{
			name:        "password-protected document gets the wording Claude Code recognizes",
			err:         &kiroclient.UpstreamError{Status: 400, Reason: "DOCUMENT_PASSWORD_PROTECTED", Message: "Password protected documents are not supported."},
			wantStatus:  http.StatusBadRequest,
			wantType:    "invalid_request_error",
			wantMessage: "The PDF specified is password protected.",
		},
		{
			name:        "document with too many pages gets the wording Claude Code recognizes",
			err:         &kiroclient.UpstreamError{Status: 400, Reason: "DOCUMENT_MAXIMUM_PAGES_EXCEEDED", Message: "The document exceeds the maximum page limit of 100 pages."},
			wantStatus:  http.StatusBadRequest,
			wantType:    "invalid_request_error",
			wantMessage: "A maximum of 100 PDF pages may be provided.",
		},
		{
			// Kiro does not say what is wrong with a corrupted PDF. Claude Code
			// drops the documents on this wording, which gets the session going.
			name:        "invalid body with a document in history blames the PDF",
			err:         &kiroclient.UpstreamError{Status: 400, Reason: "REQUEST_BODY_INVALID", Message: "Improperly formed request."},
			payload:     payloadWithHistoryDocument,
			wantStatus:  http.StatusBadRequest,
			wantType:    "invalid_request_error",
			wantMessage: "The PDF specified was not valid. Kiro answered: Improperly formed request.",
		},
		{
			name:        "invalid body with a document in the current message blames the PDF",
			err:         &kiroclient.UpstreamError{Status: 400, Reason: "REQUEST_BODY_INVALID", Message: "Improperly formed request."},
			payload:     payloadWithCurrentDocument,
			wantStatus:  http.StatusBadRequest,
			wantType:    "invalid_request_error",
			wantMessage: "The PDF specified was not valid. Kiro answered: Improperly formed request.",
		},
		{
			name:        "invalid body without documents keeps the Kiro message",
			err:         &kiroclient.UpstreamError{Status: 400, Reason: "REQUEST_BODY_INVALID", Message: "Improperly formed request."},
			wantStatus:  http.StatusBadRequest,
			wantType:    "invalid_request_error",
			wantMessage: "Improperly formed request.",
		},
		{
			name:        "other rejection with a document keeps the Kiro message",
			err:         &kiroclient.UpstreamError{Status: 400, Reason: "CONTENT_LENGTH_EXCEEDS_THRESHOLD", Message: "Input is too long."},
			payload:     payloadWithCurrentDocument,
			wantStatus:  http.StatusBadRequest,
			wantType:    "invalid_request_error",
			wantMessage: "Input is too long.",
		},
		{
			name:        "503 stays a retryable api error",
			err:         &kiroclient.UpstreamError{Status: 503},
			wantStatus:  http.StatusBadGateway,
			wantType:    "api_error",
			wantMessage: "upstream API error",
		},
		{
			name:        "200 with a transient exception envelope stays a retryable api error",
			err:         &kiroclient.UpstreamError{Status: 200, Exception: "ThrottlingException", Message: "Rate exceeded"},
			wantStatus:  http.StatusBadGateway,
			wantType:    "api_error",
			wantMessage: "upstream API error",
		},
		{
			name:        "3xx stays a retryable api error",
			err:         &kiroclient.UpstreamError{Status: 302},
			wantStatus:  http.StatusBadGateway,
			wantType:    "api_error",
			wantMessage: "upstream API error",
		},
		{
			name:        "408 stays a retryable api error",
			err:         &kiroclient.UpstreamError{Status: 408, Message: "timeout"},
			wantStatus:  http.StatusBadGateway,
			wantType:    "api_error",
			wantMessage: "upstream API error",
		},
		{
			name:        "409 stays a retryable api error",
			err:         &kiroclient.UpstreamError{Status: 409, Message: "conflict"},
			wantStatus:  http.StatusBadGateway,
			wantType:    "api_error",
			wantMessage: "upstream API error",
		},
		{
			name:        "transport error stays a retryable api error",
			err:         io.EOF,
			wantStatus:  http.StatusBadGateway,
			wantType:    "api_error",
			wantMessage: "upstream API error",
		},
		{
			name:        "timeout stays a retryable api error",
			err:         context.DeadlineExceeded,
			wantStatus:  http.StatusBadGateway,
			wantType:    "api_error",
			wantMessage: "upstream API error",
		},
		{
			name:        "long Kiro message is truncated",
			err:         &kiroclient.UpstreamError{Status: 400, Message: longMessage},
			wantStatus:  http.StatusBadRequest,
			wantType:    "invalid_request_error",
			wantMessage: longMessage[:300],
		},
		{
			name:        "long multibyte Kiro message is truncated by characters",
			err:         &kiroclient.UpstreamError{Status: 400, Message: strings.Repeat("ã", 400)},
			wantStatus:  http.StatusBadRequest,
			wantType:    "invalid_request_error",
			wantMessage: strings.Repeat("ã", 300),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			final := upstreamCallError(tt.err, "claude-x-1", &tt.payload)
			if final.status != tt.wantStatus {
				t.Errorf("status = %d, want %d", final.status, tt.wantStatus)
			}
			if final.jsonType != tt.wantType || final.sseType != tt.wantType {
				t.Errorf("types = %q/%q, want %q", final.jsonType, final.sseType, tt.wantType)
			}
			if final.jsonMessage != tt.wantMessage || final.sseMessage != tt.wantMessage {
				t.Errorf("messages = %q/%q, want %q", final.jsonMessage, final.sseMessage, tt.wantMessage)
			}
			if final.retryAfter != tt.wantRetryAfter {
				t.Errorf("retryAfter = %q, want %q", final.retryAfter, tt.wantRetryAfter)
			}
		})
	}
}
