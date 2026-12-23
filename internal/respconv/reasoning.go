package respconv

import (
	"unicode/utf8"

	"github.com/d-kuro/kirocc/internal/anthropic"
)

// accumulateRedacted records one opaque reasoning block and applies the same
// output accounting used for non-truncatable tool input.
func (a *responseAccumulator) accumulateRedacted(data string, delta *EventDelta) {
	if data == "" {
		return
	}
	a.RedactedContents = append(a.RedactedContents, data)
	a.accumulateOpaqueOutput(data)
	delta.RedactedContent = data
	if a.LocalStop {
		delta.StopSignal = true
		delta.StopReason = a.StopReason
	}
}

// accumulateOpaqueOutput counts output that cannot be truncated without
// corrupting its wire representation, such as JSON tool input or base64
// reasoning content. The stop reason is first-wins: once a local stop is
// latched (e.g. stop_sequence), later budget overruns must not overwrite it.
func (a *responseAccumulator) accumulateOpaqueOutput(content string) {
	a.outputRuneCount += utf8.RuneCountInString(content)
	if !a.LocalStop && a.maxTokensBudget > 0 && a.outputRuneCount/4 >= a.maxTokensBudget {
		a.LocalStop = true
		a.StopReason = anthropic.StopReasonMaxTokens
	}
}

// ReasoningBlocks returns this round's reasoning as the content blocks that
// replay it to the model in the next round: the signed thinking of a Claude
// model, or the redacted blobs of a GPT model. Unsigned thinking is left out
// because Kiro ignores it.
func (a *responseAccumulator) ReasoningBlocks() []anthropic.ContentBlock {
	var blocks []anthropic.ContentBlock
	if a.Signature != "" {
		blocks = append(blocks, anthropic.ContentBlock{
			Type:      anthropic.BlockTypeThinking,
			Thinking:  a.ThinkingBuf.String(),
			Signature: a.Signature,
		})
	}
	for _, data := range a.RedactedContents {
		blocks = append(blocks, anthropic.ContentBlock{Type: anthropic.BlockTypeRedactedThinking, Data: data})
	}
	return blocks
}
