package messages

import "github.com/d-kuro/kirocc/internal/models"

// upstreamMaxTokens returns the output limit to send to Kiro for the client's
// max_tokens, or 0 when the field is omitted. A limit under Kiro's minimum is
// raised to it, which still bounds what is generated and billed.
func upstreamMaxTokens(kiroModel string, requested int) int {
	if requested <= 0 || !models.SupportsMaxTokens(kiroModel) {
		return 0
	}
	return max(requested, models.MinMaxTokens)
}

// localMaxTokens returns the output limit kirocc has to enforce itself, or 0
// when Kiro enforces the client's max_tokens. Kiro counts tokens and kirocc
// only estimates them, so a second limit here could cut a complete response.
func localMaxTokens(kiroModel string, requested int) int {
	if upstreamMaxTokens(kiroModel, requested) == requested {
		return 0
	}
	return requested
}
