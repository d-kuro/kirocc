package tokencount

import (
	"bytes"
	"encoding/base64"
	json "encoding/json/v2"
	"image"
	"regexp"
	"slices"
	"sync"

	// Register decoders so image.DecodeConfig can read dimensions from the
	// image header without decoding the full pixel data.
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"

	"github.com/d-kuro/kirocc/internal/kiroproto"
	tiktoken "github.com/pkoukk/tiktoken-go"
)

const encodingName = "cl100k_base"

var (
	enc  *tiktoken.Tiktoken
	mu   sync.Mutex
	once sync.Once
)

func getEncoding() (*tiktoken.Tiktoken, error) {
	// Fast path: already initialized successfully.
	once.Do(func() {
		e, err := tiktoken.GetEncoding(encodingName)
		if err == nil {
			enc = e
		}
	})
	if enc != nil {
		return enc, nil
	}

	// Slow path: first init failed, retry under mutex.
	mu.Lock()
	defer mu.Unlock()
	if enc != nil {
		return enc, nil
	}
	e, err := tiktoken.GetEncoding(encodingName)
	if err != nil {
		return nil, err
	}
	enc = e
	return enc, nil
}

// Preload initializes the tokenizer eagerly so that the first call to
// CountBytes does not block on a BPE data fetch. Safe to call multiple times.
func Preload() {
	_, _ = getEncoding()
}

// CountBytes tokenizes the provided bytes and returns the token count.
// Returns (0, err) if the tokenizer is unavailable.
func CountBytes(data []byte) (int, error) {
	if len(data) == 0 {
		return 0, nil
	}
	e, err := getEncoding()
	if err != nil {
		return 0, err
	}
	return len(e.Encode(string(data), nil, nil)), nil
}

// fallbackImageTokens is the per-image estimate used when image dimensions
// cannot be read from the header (unsupported format or corrupt data). It
// matches Anthropic's rough ceiling for a downscaled image.
const fallbackImageTokens = 1600

// maxImageTokens caps the per-image estimate, mirroring Anthropic's practice of
// downscaling large images before metering so a single image cannot be reported
// as more than roughly this many tokens.
const maxImageTokens = 1600

// tokensPerPDFPage is the estimate for one PDF page. Kiro metered about 1,600
// (nearly empty page) to 3,250 (dense page) tokens on Claude models.
const tokensPerPDFPage = 3000

// CountPayload counts the prompt tokens for a Kiro payload while excluding
// base64 data from the tiktoken pass. The raw base64 of an image or PDF
// tokenizes into millions of tokens, which does not reflect how the backend
// meters it, so each one is blanked out and replaced with an estimate from its
// dimensions or page count. Thinking signatures are blanked out too: the
// thinking text beside them is what gets counted.
//
// The image estimate is ceil(width*height/750) capped at maxImageTokens,
// matching Anthropic's image token formula; images whose dimensions cannot be
// read fall back to fallbackImageTokens.
func CountPayload(p *kiroproto.Payload) (int, error) {
	if p == nil {
		return 0, nil
	}

	stripped, mediaTokens := stripBase64(p)

	data, err := marshalPayload(stripped)
	if err != nil {
		return 0, err
	}
	n, err := CountBytes(data)
	if err != nil {
		return 0, err
	}
	return n + mediaTokens, nil
}

// marshalPayload serializes the payload with encoding/json/v2 so the kiroproto
// union types' MarshalJSONTo methods produce the same wire bytes the client
// sends.
func marshalPayload(p *kiroproto.Payload) ([]byte, error) {
	return json.Marshal(p)
}

// stripBase64 returns a copy of the payload without the bytes of its images and
// documents and without its thinking signatures, along with the token estimate
// for those images and documents. The input payload is not mutated.
func stripBase64(p *kiroproto.Payload) (*kiroproto.Payload, int) {
	clone := *p
	tokens := 0

	stripImages := func(images []kiroproto.Image) []kiroproto.Image {
		images = slices.Clone(images)
		for i := range images {
			tokens += estimateImageTokens(images[i].Source.Bytes)
			images[i].Source.Bytes = ""
		}
		return images
	}
	stripDocuments := func(documents []kiroproto.Document) []kiroproto.Document {
		documents = slices.Clone(documents)
		for i := range documents {
			tokens += estimatePDFTokens(documents[i].Source.Bytes)
			documents[i].Source.Bytes = ""
		}
		return documents
	}

	cur := &clone.ConversationState.CurrentMessage.UserInputMessage
	cur.Images = stripImages(cur.Images)
	cur.Documents = stripDocuments(cur.Documents)

	history := slices.Clone(clone.ConversationState.History)
	for i := range history {
		if user := history[i].UserInputMessage; user != nil && len(user.Images)+len(user.Documents) > 0 {
			msg := *user
			msg.Images = stripImages(msg.Images)
			msg.Documents = stripDocuments(msg.Documents)
			history[i].UserInputMessage = &msg
		}
		if arm := history[i].AssistantResponseMessage; arm != nil && arm.ReasoningContent != nil && arm.ReasoningContent.ReasoningText != nil {
			msg := *arm
			msg.ReasoningContent = &kiroproto.ReasoningContent{
				ReasoningText: &kiroproto.ReasoningText{Text: arm.ReasoningContent.ReasoningText.Text},
			}
			history[i].AssistantResponseMessage = &msg
		}
	}
	clone.ConversationState.History = history

	return &clone, tokens
}

var pdfPageObject = regexp.MustCompile(`/Type\s*/Page\b`)

// estimatePDFTokens approximates the token cost of a base64 PDF by its number of
// pages. A PDF that keeps its page objects compressed counts as one page.
func estimatePDFTokens(b64 string) int {
	if b64 == "" {
		return 0
	}
	raw, _ := base64.StdEncoding.DecodeString(b64)
	return max(len(pdfPageObject.FindAllIndex(raw, -1)), 1) * tokensPerPDFPage
}

// estimateImageTokens approximates the token cost of a single base64 image using
// its decoded dimensions, falling back to a flat estimate when the header cannot
// be read.
func estimateImageTokens(b64 string) int {
	if b64 == "" {
		return 0
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return fallbackImageTokens
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return fallbackImageTokens
	}
	// ceil(width*height/750), matching Anthropic's documented image formula,
	// floored at 1 token and capped at maxImageTokens.
	return min(max((cfg.Width*cfg.Height+749)/750, 1), maxImageTokens)
}
