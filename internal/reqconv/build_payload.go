package reqconv

import (
	"github.com/d-kuro/kirocc/internal/advisor"
	"github.com/d-kuro/kirocc/internal/anthropic"
	"github.com/d-kuro/kirocc/internal/kiroproto"
	"github.com/d-kuro/kirocc/internal/models"
	"github.com/d-kuro/kirocc/internal/toolsearch"
	"github.com/d-kuro/kirocc/internal/websearch"
	"github.com/google/uuid"
)

// BuildOptions controls how an Anthropic request is mapped to a Kiro payload.
type BuildOptions struct {
	ProfileARN     string
	ModelID        string
	ConversationID string
	// Effort is the resolved reasoning effort level. Empty means the model does
	// not support effort or none was requested, and the field is omitted.
	Effort string
	// Thinking is the resolved thinking configuration. Nil means the model has
	// no thinking field or the client did not ask, and the field is omitted.
	Thinking *kiroproto.ThinkingConfig
	// MaxTokens is the output limit Kiro enforces. Zero means the model has no
	// such field or the client set no limit, and the field is omitted.
	MaxTokens     int
	ToolSearchCtx *toolsearch.Context
	AdvisorCtx    *advisor.Context
	WebSearchCtx  *websearch.Context
}

// BuildPayload converts an Anthropic request into a Kiro API payload.
func BuildPayload(req *anthropic.Request, options BuildOptions) (*kiroproto.Payload, *ToolNameMap, error) {
	nameMap := NewToolNameMap()

	// 1. Build system prompt and convert tools.
	systemPrompt, toolEntries := buildSystemAndTools(req, options.ToolSearchCtx, options.AdvisorCtx, options.WebSearchCtx, nameMap)

	// 2. Normalize and split messages.
	// Keyed off the converted entries, not req.Tools: a request whose only tool
	// is a server-side definition (advisor, web search) has no callable tools
	// upstream and must normalize as a tool-less conversation.
	hasTools := len(toolEntries) > 0
	msgs := Normalize(req.Messages, hasTools)
	historyMsgs, lastMsg := splitMessages(msgs)

	// Single-pass scan of the current message for tool_results and attachments.
	// The tool_result IDs also identify which trailing assistant tool round is
	// still in flight (for redacted reasoning replay in history).
	toolResults, attached := scanMessageContent(lastMsg.Content)
	currentToolResultIDs := make([]string, 0, len(toolResults))
	for _, tr := range toolResults {
		currentToolResultIDs = append(currentToolResultIDs, tr.ToolUseID)
	}

	// 3. Build history and place system prompt.
	history := buildHistory(historyMsgs, nameMap, currentToolResultIDs)
	history, lastContent := placeSystemPrompt(systemPrompt, history, ExtractTextContent(lastMsg.Content))

	// 4. Build currentMessage.
	// Extract tool_use IDs from the preceding assistant message for reordering tool results.
	var precedingToolUseIDs []string
	if len(historyMsgs) > 0 {
		precedingToolUseIDs = extractToolUseIDs(historyMsgs[len(historyMsgs)-1])
	}
	userInputMessage := buildCurrentMessage(lastContent, options.ModelID, toolEntries, toolResults, attached, precedingToolUseIDs)

	convState := kiroproto.ConversationState{
		ConversationID:  options.ConversationID,
		ChatTriggerType: kiroproto.ChatTriggerTypeManual,
		AgentTaskType:   kiroproto.AgentTaskTypeVibe,
		CurrentMessage:  kiroproto.CurrentMessage{UserInputMessage: userInputMessage},
	}
	if len(history) > 0 {
		convState.History = history
	}
	payload := &kiroproto.Payload{ConversationState: convState}
	if options.ProfileARN != "" {
		payload.ProfileARN = options.ProfileARN
	}
	payload.AdditionalModelRequestFields = additionalModelRequestFields(options)
	return payload, nameMap, nil
}

// additionalModelRequestFields maps the resolved effort, thinking and output
// limit to the schema of the target model, or returns nil when there is nothing
// to send.
func additionalModelRequestFields(options BuildOptions) *kiroproto.AdditionalModelRequestFields {
	if options.Effort == "" && options.Thinking == nil && options.MaxTokens == 0 {
		return nil
	}
	fields := &kiroproto.AdditionalModelRequestFields{Thinking: options.Thinking, MaxTokens: options.MaxTokens}
	switch {
	case options.Effort == "":
	case models.IsReasoningModel(options.ModelID):
		fields.Reasoning = &kiroproto.ReasoningConfig{Effort: options.Effort}
	default:
		fields.OutputConfig = &kiroproto.OutputConfig{Effort: options.Effort}
	}
	return fields
}

// buildSystemAndTools extracts the system prompt and converts tools.
func buildSystemAndTools(req *anthropic.Request, tsCtx *toolsearch.Context, advisorCtx *advisor.Context, wsCtx *websearch.Context, nameMap *ToolNameMap) (string, []kiroproto.ToolEntry) {
	systemPrompt := ExtractSystemPrompt(req.System)

	// Server-side tool definitions (tool search, advisor, web search) are
	// emulated in-proxy and must never reach Kiro as callable function tools.
	tools := req.Tools
	if tsCtx != nil {
		tools = tsCtx.ActiveTools
	}
	toolEntries := ConvertTools(anthropic.CallableTools(tools), nameMap)
	if tsCtx != nil {
		toolEntries = append(toolEntries, toolsearch.KiroToolSearchEntry())
	}
	if advisorCtx != nil {
		toolEntries = append(toolEntries, advisorCtx.KiroToolEntry())
	}
	if wsCtx != nil {
		toolEntries = append(toolEntries, wsCtx.KiroToolEntry())
	}
	return systemPrompt, toolEntries
}

// splitMessages splits normalized messages into history messages and the last message.
// If the last message is from the assistant, all messages go to history and a
// synthetic "Continue" user message is returned.
func splitMessages(msgs []anthropic.Message) (history []anthropic.Message, last anthropic.Message) {
	if len(msgs) == 0 {
		return nil, anthropic.Message{}
	}
	if msgs[len(msgs)-1].Role == "assistant" {
		return msgs, anthropic.Message{
			Role:    "user",
			Content: anthropic.MessageContent{Text: syntheticContinue},
		}
	}
	return msgs[:len(msgs)-1], msgs[len(msgs)-1]
}

// syntheticAck is the synthetic assistant acknowledgment that kiro-cli always
// inserts after the system prompt in history.
const syntheticAck = "I will fully incorporate this information when generating my responses, and explicitly acknowledge relevant parts of the summary when answering questions."

// syntheticAckMessageID is a deterministic UUID for the synthetic ack, computed once since the input is constant.
var syntheticAckMessageID = uuid.NewSHA1(uuid.NameSpaceURL, []byte("synthetic-ack:"+syntheticAck)).String()

// placeSystemPrompt inserts the system prompt as a dedicated history entry pair
// (user message + synthetic assistant ack). kiro-cli sends this pair in every
// request, even the first one.
// Returns a new history slice (original is not mutated) and the updated lastContent.
func placeSystemPrompt(systemPrompt string, history []kiroproto.HistoryEntry, lastContent string) ([]kiroproto.HistoryEntry, string) {
	if systemPrompt == "" {
		return history, lastContent
	}
	// Always build the system prompt pair: user message + synthetic assistant ack.
	systemPair := []kiroproto.HistoryEntry{
		{UserInputMessage: &kiroproto.HistoryUserInputMessage{
			Content: systemPrompt,
			Origin:  kiroproto.OriginKiroCLI,
		}},
		{AssistantResponseMessage: &kiroproto.AssistantResponseMessage{
			MessageID: syntheticAckMessageID,
			Content:   syntheticAck,
		}},
	}
	newHistory := make([]kiroproto.HistoryEntry, 0, len(systemPair)+len(history))
	newHistory = append(newHistory, systemPair...)
	newHistory = append(newHistory, history...)
	return newHistory, lastContent
}

// buildCurrentMessage constructs the Kiro UserInputMessage from the last Anthropic message.
func buildCurrentMessage(lastContent, modelID string, toolEntries []kiroproto.ToolEntry, toolResults []kiroproto.ToolResult, attached attachments, precedingToolUseIDs []string) kiroproto.UserInputMessage {
	msg := kiroproto.UserInputMessage{
		Content:   lastContent,
		ModelID:   modelID,
		Origin:    kiroproto.OriginKiroCLI,
		Images:    attached.images,
		Documents: attached.documents,
	}

	toolResults = ReorderToolResults(toolResults, precedingToolUseIDs)
	if len(toolEntries) > 0 || len(toolResults) > 0 {
		msg.UserInputMessageContext = &kiroproto.UserInputMessageContext{Tools: toolEntries, ToolResults: toolResults}
	}

	// Match the observed kiro-cli continuation shape:
	// tool-result-only turns keep empty currentMessage.content instead of "Continue".
	if msg.Content == "" && len(toolResults) == 0 {
		msg.Content = syntheticContinue
	}

	return msg
}
