package messages

import "github.com/d-kuro/kirocc/internal/models"

// localMaxTokens returns the output limit kirocc has to enforce itself, or 0
// when Kiro enforces the client's max_tokens. Kiro counts tokens and kirocc
// only estimates them, so a second limit here could cut a complete response.
func localMaxTokens(kiroModel string, requested int) int {
	if models.ResolveMaxTokens(kiroModel, requested) == requested {
		return 0
	}
	return requested
}
