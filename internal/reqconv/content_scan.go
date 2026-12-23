package reqconv

import (
	"fmt"
	"log/slog"
	"strings"

	"github.com/d-kuro/kirocc/internal/anthropic"
	"github.com/d-kuro/kirocc/internal/kiroproto"
)

// attachments are the images and documents of one user message.
type attachments struct {
	images    []kiroproto.Image
	documents []kiroproto.Document
}

// add collects b if it is an image or document block. Documents are expected to
// have passed normalizeDocuments.
func (a *attachments) add(b anthropic.ContentBlock) {
	if b.Source == nil {
		return
	}
	switch b.Type {
	case anthropic.BlockTypeImage:
		if img, ok := convertImageBlock(b); ok {
			a.images = append(a.images, img)
		}
	case anthropic.BlockTypeDocument:
		a.documents = append(a.documents, kiroproto.Document{
			Name:   b.Title,
			Format: "pdf",
			Source: kiroproto.DocumentSource{Bytes: b.Source.Data},
		})
	}
}

// notices returns a line for the images and one per document, so the model can
// tell which tool result an attachment of the message belongs to.
func (a *attachments) notices() []string {
	var lines []string
	if n := len(a.images); n > 0 {
		lines = append(lines, fmt.Sprintf("[%d image(s) from this tool result attached to the message]", n))
	}
	for _, d := range a.documents {
		lines = append(lines, fmt.Sprintf("[document %q from this tool result attached to the message]", d.Name))
	}
	return lines
}

// scanMessageContent walks a user message's content once and extracts
// tool_results and attachments. Used for both the current message and history
// entries, which carry the same userInputMessage shape.
//
// Attachments nested inside tool_result blocks are promoted to the message so
// they reach the model. Kiro's ToolResultContent only carries Text or JSON (see
// kiroproto.ToolResultContent), so they cannot be attached to the tool result
// itself. Without promotion, a tool that returns an image (for example Read on a
// PNG) yields no text, so stdout becomes "(empty result)" and the image is
// silently lost.
func scanMessageContent(content anthropic.MessageContent) (toolResults []kiroproto.ToolResult, attached attachments) {
	for _, b := range content.Blocks {
		if !b.IsToolResult() {
			attached.add(b)
			continue
		}
		status := kiroproto.ToolResultStatusSuccess
		exitStatus := "0"
		if b.IsError {
			status = kiroproto.ToolResultStatusError
			exitStatus = "1"
		}
		var nested attachments
		for _, cb := range b.Content.Blocks {
			nested.add(cb)
		}
		attached.images = append(attached.images, nested.images...)
		attached.documents = append(attached.documents, nested.documents...)

		var lines []string
		if text := extractToolResultContentText(b); text != "" {
			lines = append(lines, text)
		}
		stdout := strings.Join(append(lines, nested.notices()...), "\n")
		if stdout == "" {
			stdout = "(empty result)"
		}
		toolResults = append(toolResults, kiroproto.ToolResult{
			ToolUseID: b.ToolUseID,
			Status:    status,
			Content: []kiroproto.ToolResultContent{{JSON: map[string]any{
				"exit_status": exitStatus,
				"stdout":      stdout,
				"stderr":      "",
			}}},
		})
	}
	return toolResults, attached
}

// convertImageBlock converts a base64 Anthropic image block to a Kiro image.
// Non-base64 sources (for example URL references) are skipped with a warning
// because the Kiro wire format only accepts inline bytes.
func convertImageBlock(b anthropic.ContentBlock) (kiroproto.Image, bool) {
	if b.Source.Type != "base64" {
		slog.Warn("skipping non-base64 image source type", "type", b.Source.Type)
		return kiroproto.Image{}, false
	}
	format := b.Source.MediaType
	if idx := strings.LastIndex(format, "/"); idx >= 0 {
		format = format[idx+1:]
	}
	return kiroproto.Image{
		Format: format,
		Source: kiroproto.ImageSource{Bytes: b.Source.Data},
	}, true
}
