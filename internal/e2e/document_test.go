//go:build e2e

package e2e

import (
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// messageResult is the part of a non-streaming response these tests read.
type messageResult struct {
	StopReason string `json:"stop_reason"`
	Content    []struct {
		Type      string         `json:"type"`
		Text      string         `json:"text"`
		Thinking  string         `json:"thinking"`
		Signature string         `json:"signature"`
		ID        string         `json:"id"`
		Name      string         `json:"name"`
		Input     map[string]any `json:"input"`
	} `json:"content"`
	Usage struct {
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
}

func (r messageResult) text() string {
	var b strings.Builder
	for _, block := range r.Content {
		b.WriteString(block.Text)
	}
	return b.String()
}

func postForResult(t *testing.T, url string, request map[string]any) messageResult {
	t.Helper()
	resp := postMessages(t, url, mustJSONString(t, request))
	defer resp.Body.Close()
	requireStatus(t, resp, http.StatusOK)
	var result messageResult
	if err := json.UnmarshalRead(resp.Body, &result); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return result
}

// pdfWith returns a base64 PDF with one page that shows text.
func pdfWith(text string) string {
	stream := "BT /F1 24 Tf 40 100 Td (" + text + ") Tj ET"
	objects := []string{
		"<</Type/Catalog/Pages 2 0 R>>",
		"<</Type/Pages/Kids[3 0 R]/Count 1>>",
		"<</Type/Page/Parent 2 0 R/MediaBox[0 0 400 200]/Contents 4 0 R/Resources<</Font<</F1 5 0 R>>>>>>",
		fmt.Sprintf("<</Length %d>>stream\n%s\nendstream", len(stream), stream),
		"<</Type/Font/Subtype/Type1/BaseFont/Helvetica>>",
	}
	var b, xref strings.Builder
	b.WriteString("%PDF-1.4\n")
	for i, object := range objects {
		fmt.Fprintf(&xref, "%010d 00000 n \n", b.Len())
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, object)
	}
	start := b.Len()
	fmt.Fprintf(&b, "xref\n0 6\n0000000000 65535 f \n%strailer<</Size 6/Root 1 0 R>>\nstartxref\n%d\n%%%%EOF\n", xref.String(), start)
	return base64.StdEncoding.EncodeToString([]byte(b.String()))
}

func TestE2E_Documents(t *testing.T) {
	url := newRealServer(t)
	document := map[string]any{
		"type":   "document",
		"title":  "資料: note.pdf",
		"source": map[string]any{"type": "base64", "media_type": "application/pdf", "data": pdfWith("The code word is PELICAN")},
	}
	const question = "What is the code word in the PDF? Answer with the word only. If you see no PDF, answer NONE."
	readTool := map[string]any{"name": "Read", "description": "Read a file from disk", "input_schema": map[string]any{
		"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "required": []string{"path"},
	}}
	positions := []struct {
		name     string
		messages []map[string]any
	}{
		{"user message", []map[string]any{
			{"role": "user", "content": []any{document, map[string]any{"type": "text", "text": question}}},
		}},
		{"history without text", []map[string]any{
			{"role": "user", "content": []any{document}},
			{"role": "assistant", "content": "I have the PDF. What do you want to know?"},
			{"role": "user", "content": question},
		}},
		{"tool result", []map[string]any{
			{"role": "user", "content": "Read /tmp/note.pdf. " + question},
			{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "toolu_e2e_pdf_1", "name": "Read", "input": map[string]any{"path": "/tmp/note.pdf"}}}},
			{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "toolu_e2e_pdf_1", "content": []any{document}}}},
		}},
	}
	// Haiku 4.5 rejects a document in a message without text.
	for _, model := range []string{"claude-haiku-4-5", "claude-haiku-5-5", gptModel} {
		for _, position := range positions {
			t.Run(model+"/"+position.name, func(t *testing.T) {
				result := postForResult(t, url, map[string]any{
					"model": model, "max_tokens": 2048, "messages": position.messages, "tools": []any{readTool},
				})
				if !strings.Contains(result.text(), "PELICAN") {
					t.Errorf("reply = %q, want PELICAN", result.text())
				}
			})
		}
	}
}
