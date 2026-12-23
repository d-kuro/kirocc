package reqconv

import (
	"fmt"
	"path"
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

var documentNameInvalid = regexp.MustCompile(`[^A-Za-z0-9\s\-_()\[\]]`)

// convertDocuments returns a copy of a user message's blocks with only documents
// Kiro accepts, inside tool results too: PDFs whose title is a valid name, unique
// in the message. Every other document block becomes text, which holds the
// document or says why it is missing. A rejected document would fail every later
// request of the conversation too.
//
// names collects the names of the documents kept so far.
func convertDocuments(blocks []anthropic.ContentBlock, names map[string]bool) []anthropic.ContentBlock {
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

func convertDocument(b anthropic.ContentBlock, names map[string]bool) anthropic.ContentBlock {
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
func documentName(title string, names map[string]bool) string {
	base := title
	if ext := path.Ext(title); strings.EqualFold(ext, ".pdf") {
		base = strings.TrimSuffix(title, ext)
	}
	base = documentNameInvalid.ReplaceAllString(base, "-")
	base = strings.Join(strings.Fields(base), " ")
	base = strings.Trim(base[:min(len(base), maxDocumentNameLength-len("-5"))], " -")
	if base == "" {
		base = documentFallbackName
	}
	name := base
	for n := 2; names[name]; n++ {
		name = fmt.Sprintf("%s-%d", base, n)
	}
	names[name] = true
	return name
}
