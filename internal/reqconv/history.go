package reqconv

import (
	"slices"
	"strings"

	"github.com/d-kuro/kirocc/internal/anthropic"
	"github.com/d-kuro/kirocc/internal/kiroproto"
	"github.com/google/uuid"
)

// extractToolUseIDs returns the IDs of all tool_use blocks in a message's content.
func extractToolUseIDs(msg anthropic.Message) []string {
	if msg.Content.IsString() {
		return nil
	}
	var ids []string
	for _, b := range msg.Content.Blocks {
		if b.IsToolUse() {
			ids = append(ids, b.ID)
		}
	}
	return ids
}

// extractReplayableRedactedThinking returns the redacted reasoning blob to
// replay for the in-flight tool round, or "" when no blob is attributable to
// it.
//
// A blob is attributed to the nearest tool-call block (tool_use or
// server_tool_use) after it, falling back to the nearest one before it — this
// covers both kirocc's emission order (blob after its tool_use) and the
// Anthropic replay convention (thinking blocks first). Blobs attributed to a
// server_tool_use belong to an internal tool-search round whose reasoning the
// backend has already consumed; replaying them against the final tool round
// would be rejected, so they are skipped. When several blobs attribute to the
// answered round, the last one wins (blobs are never concatenated — joining
// base64 blobs would corrupt them).
func extractReplayableRedactedThinking(msg anthropic.Message, answeredIDs []string) string {
	if msg.Content.IsString() {
		return ""
	}
	blocks := msg.Content.Blocks
	answersCurrentRound := func(b anthropic.ContentBlock) bool {
		return b.IsToolUse() && slices.Contains(answeredIDs, b.ID)
	}
	isToolCall := func(b anthropic.ContentBlock) bool {
		return b.IsToolUse() || b.Type == anthropic.BlockTypeServerToolUse
	}
	var data string
	for i, b := range blocks {
		if b.Type != anthropic.BlockTypeRedactedThinking || b.Data == "" {
			continue
		}
		attributed := false
		foundNext := false
		for j := i + 1; j < len(blocks); j++ {
			if isToolCall(blocks[j]) {
				attributed = answersCurrentRound(blocks[j])
				foundNext = true
				break
			}
		}
		if !foundNext {
			for j := i - 1; j >= 0; j-- {
				if isToolCall(blocks[j]) {
					attributed = answersCurrentRound(blocks[j])
					break
				}
			}
		}
		if attributed {
			data = b.Data
		}
	}
	return data
}

// signedThinking returns the last signed thinking block of an assistant message
// in Kiro's form, or nil. Kiro takes one reasoning entry per message and ignores
// unsigned thinking.
func signedThinking(content anthropic.MessageContent) *kiroproto.ReasoningContent {
	for _, b := range slices.Backward(content.Blocks) {
		if b.Type == anthropic.BlockTypeThinking && b.Signature != "" {
			return &kiroproto.ReasoningContent{
				ReasoningText: &kiroproto.ReasoningText{Text: b.Thinking, Signature: b.Signature},
			}
		}
	}
	return nil
}

// answersToolUses reports whether any of resultIDs answers one of the given
// tool uses — i.e. the assistant's tool round is the one currently being
// continued.
func answersToolUses(toolUses []kiroproto.HistoryToolUse, resultIDs []string) bool {
	for _, tu := range toolUses {
		if slices.Contains(resultIDs, tu.ToolUseID) {
			return true
		}
	}
	return false
}

// buildHistory converts normalized Anthropic messages to Kiro history entries.
// Signed thinking is replayed on every assistant message, as the Anthropic API
// expects of its clients.
//
// currentToolResultIDs are the tool_use IDs referenced by the current (last)
// user message's tool_result blocks. A redacted reasoning blob is replayed
// only on the trailing assistant message whose tool_use IDs those results
// answer — captures show GPT turns omit reasoningContent once completed.
func buildHistory(msgs []anthropic.Message, nameMap *ToolNameMap, currentToolResultIDs []string) []kiroproto.HistoryEntry {
	var history []kiroproto.HistoryEntry

	for i, msg := range msgs {
		switch msg.Role {
		case "user":
			toolResults, attached := scanMessageContent(msg.Content)
			content := ExtractTextContent(msg.Content)
			// Kiro rejects a history entry that carries no content at all, so an
			// image-only message (its text is empty once the image block is
			// extracted) needs the same placeholder the normalizer uses for
			// synthetic turns. Tool-result turns legitimately keep empty content.
			if content == "" && len(toolResults) == 0 {
				content = syntheticEmpty
			}
			userMsg := &kiroproto.HistoryUserInputMessage{
				Content:   content,
				Origin:    kiroproto.OriginKiroCLI,
				Images:    attached.images,
				Documents: attached.documents,
			}
			// Reorder tool results to match the preceding assistant's tool_use order.
			if len(toolResults) > 1 && i > 0 && msgs[i-1].Role == "assistant" {
				toolResults = ReorderToolResults(toolResults, extractToolUseIDs(msgs[i-1]))
			}
			if len(toolResults) > 0 {
				userMsg.UserInputMessageContext = &kiroproto.UserInputMessageContext{
					ToolResults: toolResults,
				}
			}
			history = append(history, kiroproto.HistoryEntry{UserInputMessage: userMsg})

		case "assistant":
			content := ExtractTextContent(msg.Content)
			// Generate a deterministic messageId from content + toolUseIDs.
			// It must be stable across requests for the same assistant history
			// entry; a SHA1-based UUID ensures this.
			allToolUses := ExtractToolUses(msg.Content)
			for i := range allToolUses {
				allToolUses[i].Name = nameMap.Shorten(allToolUses[i].Name)
			}
			var idSeedBuilder strings.Builder
			idSeedBuilder.WriteString("assistant-msg:")
			idSeedBuilder.WriteString(content)
			for _, tu := range allToolUses {
				idSeedBuilder.WriteByte(':')
				idSeedBuilder.WriteString(tu.ToolUseID)
			}
			arm := &kiroproto.AssistantResponseMessage{
				MessageID:        uuid.NewSHA1(uuid.NameSpaceURL, []byte(idSeedBuilder.String())).String(),
				Content:          content,
				ReasoningContent: signedThinking(msg.Content),
			}

			// kiro-cli leaves thinking blocks out of history toolUses.
			if len(allToolUses) > 0 {
				arm.ToolUses = allToolUses

				// Replay the redacted reasoning blob only when this assistant's
				// tool round is still in flight (the current user message
				// answers its tool_use IDs) and it is the last assistant entry.
				if i == len(msgs)-1 && answersToolUses(allToolUses, currentToolResultIDs) {
					if data := extractReplayableRedactedThinking(msg, currentToolResultIDs); data != "" {
						arm.ReasoningContent = &kiroproto.ReasoningContent{RedactedContent: data}
					}
				}
			}

			history = append(history, kiroproto.HistoryEntry{AssistantResponseMessage: arm})
		}
	}
	return history
}
