package kiroproto

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"slices"
)

// Event represents a parsed event from the Kiro event stream.
type Event struct {
	Type         string // event type from header
	Content      string // assistantResponseEvent → content field
	ThinkingText string // reasoningContentEvent → text field
	ToolName     string // toolUseEvent
	ToolUseID    string
	ToolInput    string
	ToolStop     bool
	Credits      float64 // meteringEvent → usage field
	InputTokens  int     // meteringEvent or metadataEvent
	OutputTokens int     // meteringEvent or metadataEvent
	// metadataEvent token breakdown
	UncachedInputTokens   int
	CacheReadInputTokens  int
	CacheWriteInputTokens int
	TotalTokens           int
	// metadataEvent stop reason, and why the model refused when it is
	// StopReasonContentFiltered
	StopReason         string
	RefusalCategory    string
	RefusalExplanation string
	// reasoningContentEvent
	Signature       string
	RedactedContent string // base64-encoded
	// contextUsageEvent
	ContextUsagePercentage float64
	// messageMetadataEvent
	ConversationID string
	UtteranceID    string
	// invalidStateEvent
	InvalidStateReason string
	ErrorMessage       string
}

// ErrorText returns the error message, falling back to InvalidStateReason.
func (e Event) ErrorText() string {
	if e.ErrorMessage != "" {
		return e.ErrorMessage
	}
	return e.InvalidStateReason
}

// Kiro API event type constants.
const (
	EventAssistantResponse  = "assistantResponseEvent"
	EventReasoningContent   = "reasoningContentEvent"
	EventToolUse            = "toolUseEvent"
	EventMetadata           = "metadataEvent"
	EventMetering           = "meteringEvent"
	EventInvalidState       = "invalidStateEvent"
	EventException          = "exception"
	EventMessageMetadata    = "messageMetadataEvent"
	EventFollowupPrompt     = "followupPromptEvent"
	EventCitation           = "citationEvent"
	EventCode               = "codeEvent"
	EventCodeReference      = "codeReferenceEvent"
	EventSupplementaryLinks = "supplementaryWebLinksEvent"
	EventIntents            = "intentsEvent"
	EventInteractionComps   = "interactionComponentsEvent"
	EventDryRunSucceed      = "dryRunSucceedEvent"
	EventContextUsage       = "contextUsageEvent"
	EventInitialResponse    = "initial-response"
)

// Kiro stop reasons that say more than the frames before them. END_TURN and
// TOOL_USE have no constant: GPT models report END_TURN after tool calls, so the
// tool calls themselves are the reliable signal.
const (
	StopReasonMaxTokens             = "MAX_TOKENS"
	StopReasonContentFiltered       = "CONTENT_FILTERED"
	StopReasonContextWindowExceeded = "MODEL_CONTEXT_WINDOW_EXCEEDED"
	StopReasonPauseTurn             = "PAUSE_TURN"
	// StopReasonCompactionRequired asks the client to compact the conversation
	// before Kiro hands it to another model.
	StopReasonCompactionRequired = "COMPACTION_REQUIRED_FOR_MODEL_HANDOFF"
)

// RefusalCategoryUnknown is the refusal category that names no policy area.
const RefusalCategoryUnknown = "UNKNOWN"

// ParseStream reads AWS Event Stream binary frames from r and calls callback for each parsed Event.
// If callback returns true, parsing stops and ParseStream returns nil (early stop).
func ParseStream(ctx context.Context, r io.Reader, callback func(Event) bool) error {
	br := bufio.NewReader(r)
	var acc toolUseAccumulator

	for {
		// Check for context cancellation before reading the next frame.
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		headers, payload, err := readFrame(br)
		if err == io.EOF {
			// Flush any in-progress tool call that never received a stop frame.
			if event, ok := acc.flush(); ok {
				callback(event)
			}
			return nil
		}
		if err != nil {
			return err
		}

		msgType, eventType, errorCode, errorMessage := extractFrameHeaders(headers)

		// Unmodeled errors carry their details in headers, without an event
		// type or JSON payload. Use the existing terminal-exception path so
		// callers cannot mistake an upstream failure for a successful EOF.
		if msgType == "error" {
			if errorMessage == "" {
				errorMessage = "upstream error frame"
			}
			callback(Event{
				Type:               EventException,
				ErrorMessage:       errorMessage,
				InvalidStateReason: errorCode,
			})
			return nil
		}

		// Handle exception frames (stream-level errors).
		if msgType == "exception" {
			var m struct {
				Message string `json:"message"`
			}
			if err := json.Unmarshal(payload, &m); err != nil {
				slog.Warn("kiro: failed to decode exception payload", "err", err)
			}
			callback(Event{
				Type:               EventException,
				ErrorMessage:       m.Message,
				InvalidStateReason: eventType,
			})
			return nil
		}

		var stop bool

		switch eventType {
		case EventAssistantResponse:
			var m struct {
				Content string `json:"content"`
			}
			if err := json.Unmarshal(payload, &m); err != nil {
				return fmt.Errorf("decode %s: %w", eventType, err)
			}
			stop = callback(Event{Type: eventType, Content: m.Content})

		case EventReasoningContent:
			var m struct {
				Text            string `json:"text"`
				Signature       string `json:"signature"`
				RedactedContent string `json:"redactedContent"`
			}
			if err := json.Unmarshal(payload, &m); err != nil {
				return fmt.Errorf("decode %s: %w", eventType, err)
			}
			stop = callback(Event{
				Type:            eventType,
				ThinkingText:    m.Text,
				Signature:       m.Signature,
				RedactedContent: m.RedactedContent,
			})

		case EventToolUse:
			var raw map[string]jsontext.Value
			if err := json.Unmarshal(payload, &raw); err != nil {
				slog.Warn("kiro: failed to decode toolUseEvent payload", "err", err)
				continue
			}
			if slices.ContainsFunc(acc.update(raw), callback) {
				stop = true
			}

		case EventMetadata:
			var m struct {
				TokenUsage struct {
					UncachedInputTokens   int `json:"uncachedInputTokens"`
					OutputTokens          int `json:"outputTokens"`
					TotalTokens           int `json:"totalTokens"`
					CacheReadInputTokens  int `json:"cacheReadInputTokens"`
					CacheWriteInputTokens int `json:"cacheWriteInputTokens"`
				} `json:"tokenUsage"`
				StopReason  string `json:"stopReason"`
				StopDetails struct {
					Refusal struct {
						Category    string `json:"category"`
						Explanation string `json:"explanation"`
					} `json:"refusal"`
				} `json:"stopDetails"`
			}
			if err := json.Unmarshal(payload, &m); err == nil {
				tu := m.TokenUsage
				stop = callback(Event{
					Type:                  eventType,
					UncachedInputTokens:   tu.UncachedInputTokens,
					CacheReadInputTokens:  tu.CacheReadInputTokens,
					CacheWriteInputTokens: tu.CacheWriteInputTokens,
					OutputTokens:          tu.OutputTokens,
					TotalTokens:           tu.TotalTokens,
					InputTokens:           tu.UncachedInputTokens + tu.CacheReadInputTokens,
					StopReason:            m.StopReason,
					RefusalCategory:       m.StopDetails.Refusal.Category,
					RefusalExplanation:    m.StopDetails.Refusal.Explanation,
				})
			} else {
				slog.Warn("kiro: failed to decode event", "type", eventType, "err", err)
			}

		case EventMetering:
			var m struct {
				Usage        float64 `json:"usage"`
				InputTokens  int     `json:"inputTokens"`
				OutputTokens int     `json:"outputTokens"`
			}
			if err := json.Unmarshal(payload, &m); err == nil {
				stop = callback(Event{
					Type:         eventType,
					Credits:      m.Usage,
					InputTokens:  m.InputTokens,
					OutputTokens: m.OutputTokens,
				})
			} else {
				slog.Warn("kiro: failed to decode event", "type", eventType, "err", err)
			}

		case EventInvalidState:
			var m struct {
				Reason  string `json:"reason"`
				Message string `json:"message"`
			}
			if err := json.Unmarshal(payload, &m); err != nil {
				return fmt.Errorf("decode %s: %w", eventType, err)
			}
			stop = callback(Event{
				Type:               eventType,
				InvalidStateReason: m.Reason,
				ErrorMessage:       m.Message,
			})

		case EventMessageMetadata:
			var m struct {
				ConversationID string `json:"conversationId"`
				UtteranceID    string `json:"utteranceId"`
			}
			if err := json.Unmarshal(payload, &m); err == nil {
				stop = callback(Event{
					Type:           eventType,
					ConversationID: m.ConversationID,
					UtteranceID:    m.UtteranceID,
				})
			} else {
				slog.Warn("kiro: failed to decode event", "type", eventType, "err", err)
			}

		case EventContextUsage:
			var m struct {
				ContextUsagePercentage float64 `json:"contextUsagePercentage"`
			}
			if err := json.Unmarshal(payload, &m); err == nil {
				stop = callback(Event{
					Type:                   eventType,
					ContextUsagePercentage: m.ContextUsagePercentage,
				})
			} else {
				slog.Warn("kiro: failed to decode event", "type", eventType, "err", err)
			}

		case EventFollowupPrompt, EventCitation, EventCode, EventCodeReference,
			EventSupplementaryLinks, EventIntents, EventInteractionComps,
			EventDryRunSucceed, EventInitialResponse:
			// Known no-op events — silently ignore.

		default:
			if eventType != "" {
				p := string(payload[:min(len(payload), 200)])
				if len(payload) > 200 {
					p += "..."
				}
				slog.Warn("kiro: unknown event type (ignored)", "type", eventType, "payload", p)
			}
		}

		if stop {
			return nil
		}
	}
}
