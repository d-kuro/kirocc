package kiroproto

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
)

// Constants for Kiro API field values.
const (
	OriginKiroCLI           = "KIRO_CLI"
	ChatTriggerTypeManual   = "MANUAL"
	AgentTaskTypeVibe       = "vibe"
	ToolResultStatusSuccess = "success"
	ToolResultStatusError   = "error"
)

// Payload is the top-level request body for the Kiro API.
type Payload struct {
	ConversationState            ConversationState             `json:"conversationState"`
	ProfileARN                   string                        `json:"profileArn,omitempty"`
	AdditionalModelRequestFields *AdditionalModelRequestFields `json:"additionalModelRequestFields,omitempty"`
}

// AdditionalModelRequestFields carries model-specific request options at the
// request root (sibling of conversationState/profileArn). OutputConfig,
// Thinking and MaxTokens belong to the Claude family, Reasoning to the GPT 5.6
// family; the backend schemas are mutually exclusive per model.
type AdditionalModelRequestFields struct {
	OutputConfig *OutputConfig    `json:"output_config,omitempty"`
	Thinking     *ThinkingConfig  `json:"thinking,omitempty"`
	MaxTokens    int              `json:"max_tokens,omitzero"`
	Reasoning    *ReasoningConfig `json:"reasoning,omitempty"`
}

// ThinkingConfig switches thinking on (adaptive) or off (disabled). Several
// models do not think unless it is sent, whatever the effort.
type ThinkingConfig struct {
	Type string `json:"type"`
	// Display selects summarized or omitted thinking text; the backend
	// summarizes when it is absent.
	Display string `json:"display,omitempty"`
}

// OutputConfig carries the reasoning effort level (low/medium/high/xhigh/max).
type OutputConfig struct {
	Effort string `json:"effort,omitempty"`
}

// ReasoningConfig carries the GPT 5.6 reasoning effort level
// (none/low/medium/high/xhigh/max).
type ReasoningConfig struct {
	Effort string `json:"effort,omitempty"`
}

// ConversationState holds the conversation context for the Kiro API.
type ConversationState struct {
	ConversationID  string         `json:"conversationId,omitempty"`
	ChatTriggerType string         `json:"chatTriggerType"`
	AgentTaskType   string         `json:"agentTaskType"`
	CurrentMessage  CurrentMessage `json:"currentMessage,omitzero"`
	History         []HistoryEntry `json:"history,omitempty"`
}

// CurrentMessage wraps the current user input message.
type CurrentMessage struct {
	UserInputMessage UserInputMessage `json:"userInputMessage"`
}

// UserInputMessage represents a user's input in the Kiro API.
type UserInputMessage struct {
	Content                 string                   `json:"content"`
	ModelID                 string                   `json:"modelId,omitempty"`
	Origin                  string                   `json:"origin,omitempty"`
	UserInputMessageContext *UserInputMessageContext `json:"userInputMessageContext,omitempty"`
	Images                  []Image                  `json:"images,omitempty"`
	Documents               []Document               `json:"documents,omitempty"`
}

// UserInputMessageContext holds the tools and tool results.
type UserInputMessageContext struct {
	Tools       []ToolEntry  `json:"tools,omitempty"`
	ToolResults []ToolResult `json:"toolResults,omitempty"`
}

// ToolEntry is an element of the tools array.
type ToolEntry struct {
	ToolSpecification ToolSpecification `json:"toolSpecification"`
}

// ToolSpecification defines a tool in the Kiro API.
type ToolSpecification struct {
	Name        string      `json:"name"`
	Description string      `json:"description"`
	InputSchema InputSchema `json:"inputSchema"`
}

// InputSchema wraps the JSON schema for a tool's input.
type InputSchema struct {
	JSON map[string]any `json:"json"`
}

// ToolResult represents a tool execution result.
type ToolResult struct {
	ToolUseID string              `json:"toolUseId"`
	Status    string              `json:"status"`
	Content   []ToolResultContent `json:"content"`
}

// ToolResultContent holds the content of a tool result.
// Exactly one of Text or JSON should be set.
type ToolResultContent struct {
	Text string         `json:"text,omitempty"`
	JSON map[string]any `json:"json,omitempty"`
}

// Image represents an image in the Kiro API.
type Image struct {
	Format string      `json:"format"`
	Source ImageSource `json:"source,omitzero"`
}

// ImageSource holds the base64-encoded image bytes.
type ImageSource struct {
	Bytes string `json:"bytes"`
}

// Document represents a document in the Kiro API. Kiro wants its name unique in
// a message.
type Document struct {
	Name   string         `json:"name"`
	Format string         `json:"format"`
	Source DocumentSource `json:"source,omitzero"`
}

// DocumentSource holds the base64-encoded document bytes.
type DocumentSource struct {
	Bytes string `json:"bytes"`
}

// HistoryEntry is a union: either userInputMessage or assistantResponseMessage.
type HistoryEntry struct {
	UserInputMessage         *HistoryUserInputMessage  `json:"userInputMessage,omitempty"`
	AssistantResponseMessage *AssistantResponseMessage `json:"assistantResponseMessage,omitempty"`
}

// MarshalJSONTo produces either {"userInputMessage": ...} or {"assistantResponseMessage": ...}.
func (he HistoryEntry) MarshalJSONTo(enc *jsontext.Encoder) error {
	if he.AssistantResponseMessage != nil {
		return json.MarshalEncode(enc, struct {
			AssistantResponseMessage *AssistantResponseMessage `json:"assistantResponseMessage"`
		}{AssistantResponseMessage: he.AssistantResponseMessage})
	}
	return json.MarshalEncode(enc, struct {
		UserInputMessage *HistoryUserInputMessage `json:"userInputMessage"`
	}{UserInputMessage: he.UserInputMessage})
}

// HistoryUserInputMessage is a user message within history. It carries the same
// fields as UserInputMessage, images and documents included: history entries are
// the same userInputMessage shape, so an image or document sent in an earlier
// turn stays visible to the model on every following request.
type HistoryUserInputMessage struct {
	Content                 string                   `json:"content"`
	ModelID                 string                   `json:"modelId,omitempty"`
	Origin                  string                   `json:"origin,omitempty"`
	UserInputMessageContext *UserInputMessageContext `json:"userInputMessageContext,omitempty"`
	Images                  []Image                  `json:"images,omitempty"`
	Documents               []Document               `json:"documents,omitempty"`
}

// AssistantResponseMessage is an assistant message within history.
// Field declaration order is the wire order (HistoryEntry.MarshalJSONTo
// re-marshals the struct): reasoningContent must follow toolUses to match
// kiro-cli captures.
type AssistantResponseMessage struct {
	MessageID        string            `json:"messageId,omitempty"`
	Content          string            `json:"content"`
	ToolUses         []HistoryToolUse  `json:"toolUses,omitempty"`
	ReasoningContent *ReasoningContent `json:"reasoningContent,omitempty"`
}

// ReasoningContent carries the reasoning behind an assistant message back to
// the model. Exactly one field is set: ReasoningText for Claude models,
// RedactedContent for GPT 5.6 models, which require their opaque blob replayed
// on tool-use continuation.
type ReasoningContent struct {
	ReasoningText   *ReasoningText `json:"reasoningText,omitempty"`
	RedactedContent string         `json:"redactedContent,omitempty"` // base64-encoded
}

// ReasoningText is Claude thinking as the model returned it. The signature
// holds the full thinking; the text may be a summary or empty.
type ReasoningText struct {
	Text      string `json:"text"`
	Signature string `json:"signature"`
}

// HistoryToolUse represents a tool call in an assistant history message.
type HistoryToolUse struct {
	ToolUseID string `json:"toolUseId"`
	Name      string `json:"name"`
	Input     any    `json:"input"`
}
