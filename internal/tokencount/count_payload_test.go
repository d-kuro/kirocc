package tokencount

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"

	"github.com/d-kuro/kirocc/internal/kiroproto"
)

// pngBase64 builds a solid-color PNG of the given size and returns its base64.
func pngBase64(t *testing.T, w, h int) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, color.RGBA{R: 10, G: 20, B: 30, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func payloadWithImage(b64 string) *kiroproto.Payload {
	return &kiroproto.Payload{
		ConversationState: kiroproto.ConversationState{
			CurrentMessage: kiroproto.CurrentMessage{
				UserInputMessage: kiroproto.UserInputMessage{
					Content: "describe this",
					Images: []kiroproto.Image{
						{Format: "png", Source: kiroproto.ImageSource{Bytes: b64}},
					},
				},
			},
		},
	}
}

// A large image must not inflate the count by its base64 length: the bytes are
// excluded from tiktoken and replaced with a bounded per-image estimate.
func TestCountPayload_ExcludesImageBytes(t *testing.T) {
	b64 := pngBase64(t, 200, 200) // 200*200/750 = ~54 tokens, well under the cap
	p := payloadWithImage(b64)

	got, err := CountPayload(p)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Counting the raw bytes directly would tokenize the base64 blob and dwarf
	// the dimension estimate. Prove the image bytes were excluded.
	rawCount := len(b64) // base64 chars; tiktoken count is on this order or higher
	if got >= rawCount {
		t.Fatalf("image bytes not excluded: payload count %d >= base64 length %d", got, rawCount)
	}

	// The estimate for a 200x200 image is ceil(40000/750) = 54.
	if est := estimateImageTokens(b64); est != 54 {
		t.Fatalf("estimateImageTokens(200x200) = %d, want 54", est)
	}
}

// estimateImageTokens applies the ceil(w*h/750) formula, the cap, and the
// undecodable fallback.
func TestEstimateImageTokens(t *testing.T) {
	if est := estimateImageTokens(pngBase64(t, 200, 200)); est != 54 {
		t.Errorf("200x200 = %d, want 54", est)
	}
	if est := estimateImageTokens(pngBase64(t, 1, 1)); est != 1 {
		t.Errorf("1x1 = %d, want 1 (floor)", est)
	}
	if est := estimateImageTokens(pngBase64(t, 2000, 2000)); est != maxImageTokens {
		t.Errorf("2000x2000 = %d, want cap %d", est, maxImageTokens)
	}
	undecodable := base64.StdEncoding.EncodeToString([]byte("not an image"))
	if est := estimateImageTokens(undecodable); est != fallbackImageTokens {
		t.Errorf("undecodable = %d, want fallback %d", est, fallbackImageTokens)
	}
	if est := estimateImageTokens(""); est != 0 {
		t.Errorf("empty = %d, want 0", est)
	}
}

// History images are counted too, and the input payload is not mutated.
func TestCountPayload_HistoryImagesAndNoMutation(t *testing.T) {
	b64 := pngBase64(t, 150, 150)
	p := &kiroproto.Payload{
		ConversationState: kiroproto.ConversationState{
			CurrentMessage: kiroproto.CurrentMessage{
				UserInputMessage: kiroproto.UserInputMessage{Content: "follow up"},
			},
			History: []kiroproto.HistoryEntry{
				{
					UserInputMessage: &kiroproto.UserInputMessage{
						Content: "earlier",
						Images: []kiroproto.Image{
							{Format: "png", Source: kiroproto.ImageSource{Bytes: b64}},
						},
					},
				},
			},
		},
	}

	got, err := CountPayload(p)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	rawCount := len(b64)
	if got >= rawCount {
		t.Fatalf("history image bytes not excluded: count %d >= base64 length %d", got, rawCount)
	}

	// Original payload must still hold the image bytes.
	if p.ConversationState.History[0].UserInputMessage.Images[0].Source.Bytes != b64 {
		t.Fatal("CountPayload mutated the input payload's history image bytes")
	}
}

// A PDF counts per page, not by the length of its base64.
func TestCountPayload_Documents(t *testing.T) {
	pdf := func(pages int) string {
		body := "%PDF-1.4\n<</Type/Pages/Count 9>>" + strings.Repeat("<</Type /Page /Parent 2 0 R>>", pages) + strings.Repeat("x", 9000)
		return base64.StdEncoding.EncodeToString([]byte(body))
	}
	count := func(data string, history bool) int {
		t.Helper()
		p := &kiroproto.Payload{}
		documents := []kiroproto.Document{{Name: "document", Format: "pdf", Source: kiroproto.DocumentSource{Bytes: data}}}
		if history {
			p.ConversationState.History = []kiroproto.HistoryEntry{{UserInputMessage: &kiroproto.UserInputMessage{Documents: documents}}}
		} else {
			p.ConversationState.CurrentMessage.UserInputMessage.Documents = documents
		}
		n, err := CountPayload(p)
		if err != nil {
			t.Fatal(err)
		}
		if documents[0].Source.Bytes != data {
			t.Error("CountPayload changed the payload")
		}
		return n
	}
	for _, history := range []bool{false, true} {
		base := count("", history)
		tests := []struct {
			name string
			data string
			want int
		}{
			{"three pages", pdf(3), 3 * tokensPerPDFPage},
			{"more pages than Kiro accepts", pdf(150), maxPDFPages * tokensPerPDFPage},
			{"pages hidden in compressed objects", pdf(0), tokensPerPDFPage},
			{"not base64", "***", tokensPerPDFPage},
		}
		for _, tt := range tests {
			t.Run(fmt.Sprintf("%s/history=%t", tt.name, history), func(t *testing.T) {
				if got := count(tt.data, history) - base; got != tt.want {
					t.Errorf("document tokens = %d, want %d", got, tt.want)
				}
			})
		}
	}
}

// A signature is opaque base64 that Kiro does not bill as text.
func TestCountPayload_ExcludesThinkingSignature(t *testing.T) {
	payload := func(signature string) *kiroproto.Payload {
		return &kiroproto.Payload{ConversationState: kiroproto.ConversationState{History: []kiroproto.HistoryEntry{
			{AssistantResponseMessage: &kiroproto.AssistantResponseMessage{
				Content:          "answer",
				ReasoningContent: &kiroproto.ReasoningContent{ReasoningText: &kiroproto.ReasoningText{Text: "plan", Signature: signature}},
			}},
		}}}
	}
	want, err := CountPayload(payload(""))
	if err != nil {
		t.Fatal(err)
	}
	signature := strings.Repeat("Ab3/", 500)
	signed := payload(signature)
	got, err := CountPayload(signed)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("count with a signature = %d, want %d", got, want)
	}
	if signed.ConversationState.History[0].AssistantResponseMessage.ReasoningContent.ReasoningText.Signature != signature {
		t.Error("CountPayload changed the payload")
	}
}

func TestCountPayload_Nil(t *testing.T) {
	n, err := CountPayload(nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n != 0 {
		t.Fatalf("expected 0 for nil payload, got %d", n)
	}
}

// Guard: a base64 string that happens to contain JSON-ish text must not leak
// into the counted document (regression intent of the whole change).
func TestCountPayload_NoBytesLeak(t *testing.T) {
	marker := strings.Repeat("ZZZZ", 500)
	p := payloadWithImage(marker)
	stripped, tokens := stripBase64(p)
	data, err := marshalPayload(stripped)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if bytes.Contains(data, []byte(marker)) {
		t.Fatal("image bytes leaked into the counted payload")
	}
	if tokens != fallbackImageTokens {
		t.Fatalf("tokens = %d, want the estimate %d for the image", tokens, fallbackImageTokens)
	}
}
