package reqconv

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/d-kuro/kirocc/internal/anthropic"
)

// Kiro rejects a request that breaks one of these limits.
const (
	maxDocumentsPerMessage = 5
	maxDocumentNameLength  = 200
)

const (
	documentFallbackName = "document"
	// documentPlaceholder is the text of a message that has documents only. Some
	// models reject a document in a message without text.
	documentPlaceholder = "(document attached)"
)

var (
	documentNameInvalid = regexp.MustCompile(`[^A-Za-z0-9\s\-_()\[\]]`)
	documentNameSpaces  = regexp.MustCompile(`\s+`)
)

// normalizeDocuments leaves only documents Kiro accepts: PDFs whose title is a
// valid name, unique in the message. Every other document block becomes text,
// which holds the document or says why it is missing. A rejected document would
// fail every later request of the conversation too.
func normalizeDocuments(msgs []anthropic.Message) []anthropic.Message {
	msgs = slices.Clone(msgs)
	for i := range msgs {
		if !containsDocument(msgs[i].Content.Blocks) {
			continue
		}
		names := make(map[string]struct{})
		content := anthropic.MessageContent{Blocks: convertDocuments(msgs[i].Content.Blocks, names)}
		if len(names) > 0 && ExtractTextContent(content) == "" {
			content.Blocks = append(content.Blocks, anthropic.ContentBlock{Type: anthropic.BlockTypeText, Text: documentPlaceholder})
		}
		msgs[i].Content = content
	}
	return msgs
}

func containsDocument(blocks []anthropic.ContentBlock) bool {
	for i := range blocks {
		if blocks[i].Type == anthropic.BlockTypeDocument || containsDocument(blocks[i].Content.Blocks) {
			return true
		}
	}
	return false
}

// convertDocuments returns a copy of blocks with its documents converted, those
// inside tool results included. names collects the names of the kept documents.
func convertDocuments(blocks []anthropic.ContentBlock, names map[string]struct{}) []anthropic.ContentBlock {
	blocks = slices.Clone(blocks)
	for i, b := range blocks {
		switch {
		case b.Type == anthropic.BlockTypeDocument:
			blocks[i] = convertDocument(b, names)
		case b.IsToolResult():
			blocks[i].Content.Blocks = convertDocuments(b.Content.Blocks, names)
		}
	}
	return blocks
}

func convertDocument(b anthropic.ContentBlock, names map[string]struct{}) anthropic.ContentBlock {
	var source anthropic.MediaSource
	if b.Source != nil {
		source = *b.Source
	}
	switch {
	case source.Type == "text":
		return inlineDocument(b.Title, source.Data)
	case source.Type != "base64":
		return missingDocument(b.Title, fmt.Sprintf("source type %q is not supported", source.Type))
	case source.MediaType != "application/pdf":
		return missingDocument(b.Title, fmt.Sprintf("media type %q is not supported", source.MediaType))
	case len(names) == maxDocumentsPerMessage:
		return missingDocument(b.Title, fmt.Sprintf("Kiro accepts at most %d documents per message", maxDocumentsPerMessage))
	}
	b.Title = documentName(b.Title, names)
	return b
}

func inlineDocument(title, text string) anthropic.ContentBlock {
	tag := "<document>"
	if title != "" {
		tag = fmt.Sprintf("<document title=%q>", title)
	}
	return anthropic.ContentBlock{Type: anthropic.BlockTypeText, Text: tag + "\n" + text + "\n</document>"}
}

func missingDocument(title, reason string) anthropic.ContentBlock {
	label := "document"
	if title != "" {
		label = fmt.Sprintf("document %q", title)
	}
	return anthropic.ContentBlock{Type: anthropic.BlockTypeText, Text: fmt.Sprintf("[%s not attached: %s]", label, reason)}
}

// documentName turns a title into a name Kiro accepts and adds it to names. The
// same messages always give the same names, which keeps the prompt cacheable.
func documentName(title string, names map[string]struct{}) string {
	base := title
	if stem := len(base) - len(".pdf"); stem >= 0 && strings.EqualFold(base[stem:], ".pdf") {
		base = base[:stem]
	}
	base = documentNameInvalid.ReplaceAllString(base, "-")
	base = documentNameSpaces.ReplaceAllString(base, " ")
	base = strings.Trim(base[:min(len(base), maxDocumentNameLength-len("-5"))], " -")
	if base == "" {
		base = documentFallbackName
	}
	name := base
	for n := 2; ; n++ {
		if _, taken := names[name]; !taken {
			break
		}
		name = fmt.Sprintf("%s-%d", base, n)
	}
	names[name] = struct{}{}
	return name
}
