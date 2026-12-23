package reqconv

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/d-kuro/kirocc/internal/anthropic"
	"github.com/d-kuro/kirocc/internal/kiroproto"
)

func documentBlock(title, sourceType, mediaType, data string) anthropic.ContentBlock {
	return anthropic.ContentBlock{
		Type:   anthropic.BlockTypeDocument,
		Title:  title,
		Source: &anthropic.MediaSource{Type: sourceType, MediaType: mediaType, Data: data},
	}
}

func pdfBlock(title, data string) anthropic.ContentBlock {
	return documentBlock(title, "base64", "application/pdf", data)
}

func textBlock(text string) anthropic.ContentBlock {
	return anthropic.ContentBlock{Type: anthropic.BlockTypeText, Text: text}
}

func userMessage(blocks ...anthropic.ContentBlock) anthropic.Message {
	return anthropic.Message{Role: "user", Content: anthropic.MessageContent{Blocks: blocks}}
}

func pdfDocument(name, data string) kiroproto.Document {
	return kiroproto.Document{Name: name, Format: "pdf", Source: kiroproto.DocumentSource{Bytes: data}}
}

func buildCurrent(t *testing.T, msgs []anthropic.Message, tools ...anthropic.Tool) kiroproto.UserInputMessage {
	t.Helper()
	payload, _, err := BuildPayload(&anthropic.Request{Messages: msgs, Tools: tools}, BuildOptions{ModelID: "claude-sonnet-5"})
	if err != nil {
		t.Fatal(err)
	}
	return payload.ConversationState.CurrentMessage.UserInputMessage
}

func TestBuildPayload_Documents(t *testing.T) {
	tests := []struct {
		name          string
		blocks        []anthropic.ContentBlock
		wantDocuments []kiroproto.Document
		wantContent   string
	}{
		{
			name:          "pdf",
			blocks:        []anthropic.ContentBlock{pdfBlock("", "cGRm"), textBlock("summarize")},
			wantDocuments: []kiroproto.Document{pdfDocument("document", "cGRm")},
			wantContent:   "summarize",
		},
		{
			// Most models reject a document in a message without text.
			name:          "pdf without text",
			blocks:        []anthropic.ContentBlock{pdfBlock("", "cGRm")},
			wantDocuments: []kiroproto.Document{pdfDocument("document", "cGRm")},
			wantContent:   "(document attached)",
		},
		{
			// Kiro limits the characters of a name and wants it unique in a message.
			name: "names",
			blocks: []anthropic.ContentBlock{
				pdfBlock("Q3 report_v2.pdf", "YQ=="), pdfBlock("a/b:  c.PDF", "Yg=="), pdfBlock("資料", "Yw=="),
				pdfBlock("", "ZA=="), pdfBlock("Q3 report_v2", "ZQ=="), textBlock("compare"),
			},
			wantDocuments: []kiroproto.Document{
				pdfDocument("Q3 report_v2", "YQ=="), pdfDocument("a-b- c", "Yg=="), pdfDocument("document", "Yw=="),
				pdfDocument("document-2", "ZA=="), pdfDocument("Q3 report_v2-2", "ZQ=="),
			},
			wantContent: "compare",
		},
		{
			name:        "text source",
			blocks:      []anthropic.ContentBlock{documentBlock("notes.txt", "text", "text/plain", "buy milk"), textBlock("what to buy?")},
			wantContent: "<document title=\"notes.txt\">\nbuy milk\n</document> what to buy?",
		},
		{
			name:        "text source without a title",
			blocks:      []anthropic.ContentBlock{documentBlock("", "text", "text/plain", "buy milk")},
			wantContent: "<document>\nbuy milk\n</document>",
		},
		{
			name:        "source kirocc cannot read",
			blocks:      []anthropic.ContentBlock{documentBlock("spec", "url", "", ""), textBlock("summarize")},
			wantContent: `[document "spec" not attached: source type "url" is not supported] summarize`,
		},
		{
			name:        "media type kirocc cannot read",
			blocks:      []anthropic.ContentBlock{documentBlock("", "base64", "application/zip", "eA=="), textBlock("summarize")},
			wantContent: `[document not attached: media type "application/zip" is not supported] summarize`,
		},
		{
			name:        "no source",
			blocks:      []anthropic.ContentBlock{{Type: anthropic.BlockTypeDocument}, textBlock("summarize")},
			wantContent: `[document not attached: source type "" is not supported] summarize`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildCurrent(t, []anthropic.Message{userMessage(tt.blocks...)})
			if !reflect.DeepEqual(got.Documents, tt.wantDocuments) {
				t.Errorf("documents = %+v, want %+v", got.Documents, tt.wantDocuments)
			}
			if got.Content != tt.wantContent {
				t.Errorf("content = %q, want %q", got.Content, tt.wantContent)
			}
		})
	}
}

// readRound is a conversation in which one assistant turn reads files and the
// user turn returns one tool result per given content.
func readRound(results ...[]anthropic.ContentBlock) []anthropic.Message {
	var uses, answers []anthropic.ContentBlock
	for i, content := range results {
		id := fmt.Sprintf("toolu_%d", i+1)
		uses = append(uses, anthropic.ContentBlock{Type: anthropic.BlockTypeToolUse, ID: id, Name: "Read", Input: map[string]any{}})
		answers = append(answers, anthropic.ContentBlock{Type: anthropic.BlockTypeToolResult, ToolUseID: id, Content: anthropic.MessageContent{Blocks: content}})
	}
	return []anthropic.Message{
		{Role: "user", Content: anthropic.MessageContent{Text: "read the files"}},
		{Role: "assistant", Content: anthropic.MessageContent{Blocks: uses}},
		userMessage(answers...),
	}
}

var readTool = anthropic.Tool{Name: "Read", InputSchema: map[string]any{"type": "object"}}

func stdouts(results []kiroproto.ToolResult) []string {
	var out []string
	for _, r := range results {
		out = append(out, r.Content[0].JSON["stdout"].(string))
	}
	return out
}

// Claude Code's Read tool returns a PDF inside the tool result, which Kiro can
// only carry on the message.
func TestBuildPayload_DocumentInToolResult(t *testing.T) {
	msgs := readRound(
		[]anthropic.ContentBlock{textBlock("PDF file read: a.pdf"), pdfBlock("", "YQ==")},
		[]anthropic.ContentBlock{documentBlock("", "text", "text/plain", "plain")},
	)
	wantDocuments := []kiroproto.Document{pdfDocument("document", "YQ==")}
	wantStdouts := []string{
		"PDF file read: a.pdf\n[document \"document\" from this tool result attached to the message]",
		"<document>\nplain\n</document>",
	}
	check := func(t *testing.T, content string, documents []kiroproto.Document, results []kiroproto.ToolResult) {
		t.Helper()
		if !reflect.DeepEqual(documents, wantDocuments) {
			t.Errorf("documents = %+v, want %+v", documents, wantDocuments)
		}
		if got := stdouts(results); !slices.Equal(got, wantStdouts) {
			t.Errorf("stdout = %q, want %q", got, wantStdouts)
		}
		if content != "(document attached)" {
			t.Errorf("content = %q, want the document placeholder", content)
		}
	}

	t.Run("current message", func(t *testing.T) {
		got := buildCurrent(t, msgs, readTool)
		check(t, got.Content, got.Documents, got.UserInputMessageContext.ToolResults)
	})
	t.Run("history", func(t *testing.T) {
		payload, _, err := BuildPayload(&anthropic.Request{
			Tools: []anthropic.Tool{readTool},
			Messages: append(slices.Clone(msgs),
				anthropic.Message{Role: "assistant", Content: anthropic.MessageContent{Text: "done"}},
				anthropic.Message{Role: "user", Content: anthropic.MessageContent{Text: "thanks"}}),
		}, BuildOptions{ModelID: "claude-sonnet-5"})
		if err != nil {
			t.Fatal(err)
		}
		got := payload.ConversationState.History[2].UserInputMessage
		check(t, got.Content, got.Documents, got.UserInputMessageContext.ToolResults)
	})
	t.Run("request is not changed", func(t *testing.T) {
		if got := msgs[2].Content.Blocks[0].Content.Blocks[1]; !reflect.DeepEqual(got, pdfBlock("", "YQ==")) {
			t.Errorf("document block = %+v, want it unchanged", got)
		}
	})
}

// Kiro rejects a sixth document. Failing would leave the conversation stuck, so
// the model is told what is missing.
func TestBuildPayload_DocumentLimit(t *testing.T) {
	var results [][]anthropic.ContentBlock
	for range 6 {
		results = append(results, []anthropic.ContentBlock{pdfBlock("", "YQ==")})
	}
	got := buildCurrent(t, readRound(results...), readTool)
	if len(got.Documents) != 5 {
		t.Errorf("documents = %d, want 5", len(got.Documents))
	}
	last := stdouts(got.UserInputMessageContext.ToolResults)[5]
	if want := "[document not attached: Kiro accepts at most 5 documents per message]"; last != want {
		t.Errorf("sixth stdout = %q, want %q", last, want)
	}
}

// Without tools the tool rounds turn into text. Their images and documents stay
// attached, so an advisor sees what the executor read.
func TestBuildPayload_TextualizedToolResultKeepsMedia(t *testing.T) {
	image := anthropic.ContentBlock{Type: anthropic.BlockTypeImage, Source: &anthropic.MediaSource{Type: "base64", MediaType: "image/png", Data: "aW1n"}}
	got := buildCurrent(t, readRound([]anthropic.ContentBlock{textBlock("read"), image, pdfBlock("", "YQ==")}))
	if len(got.Images) != 1 || !reflect.DeepEqual(got.Documents, []kiroproto.Document{pdfDocument("document", "YQ==")}) {
		t.Errorf("images = %+v, documents = %+v, want one of each", got.Images, got.Documents)
	}
	if !strings.Contains(got.Content, "[Tool Result (toolu_1)]\nread") {
		t.Errorf("content = %q, want the tool result text", got.Content)
	}
}
