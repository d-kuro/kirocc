package reqconv

import (
	"github.com/d-kuro/kirocc/internal/anthropic"
	"github.com/d-kuro/kirocc/internal/kiroproto"
)

// ConvertTools converts Anthropic tool definitions to Kiro tool entries.
// Names exceeding 64 characters are shortened via nameMap.
func ConvertTools(tools []anthropic.Tool, nameMap *ToolNameMap) []kiroproto.ToolEntry {
	var entries []kiroproto.ToolEntry

	for _, t := range tools {
		name := nameMap.Shorten(t.Name)

		desc := t.Description
		if desc == "" {
			desc = "Tool: " + t.Name
		}

		entries = append(entries, kiroproto.ToolEntry{
			ToolSpecification: kiroproto.ToolSpecification{
				Name:        name,
				Description: desc,
				InputSchema: kiroproto.InputSchema{JSON: EnsureObjectRoot(SanitizeJSONSchema(t.InputSchema))},
			},
		})
	}

	return entries
}
