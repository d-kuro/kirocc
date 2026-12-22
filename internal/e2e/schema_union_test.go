//go:build e2e

package e2e

import (
	"encoding/json/v2"
	"testing"
)

// TestE2E_ToolSchemaUnion sends a tool whose schema mixes types and object
// alternatives. Kiro must accept the merged schema, and the model must be able
// to pick a value that exists only in the second alternative.
func TestE2E_ToolSchemaUnion(t *testing.T) {
	url := newRealServer(t)
	for _, model := range []string{"claude-sonnet-4-6", gptModel} {
		t.Run(model, func(t *testing.T) {
			resp := postMessages(t, url, `{
				"model": "`+model+`",
				"max_tokens": 1024,
				"messages": [{"role": "user", "content": "Call the scan tool once with targets set to the list [\"a.go\", \"b.go\"] and action of kind full with depth 3."}],
				"tools": [{"name": "scan", "description": "Scan files", "input_schema": {
					"type": "object",
					"properties": {
						"targets": {"anyOf": [{"type": "string"}, {"type": "array", "items": {"type": "string"}}]},
						"action": {"oneOf": [
							{"type": "object", "properties": {"kind": {"const": "fast"}}, "required": ["kind"]},
							{"type": "object", "properties": {"kind": {"const": "full"}, "depth": {"type": "integer"}}, "required": ["kind"]}
						]}
					},
					"required": ["targets", "action"]
				}}]
			}`)
			defer func() { _ = resp.Body.Close() }()
			requireStatus(t, resp, 200)

			var result struct {
				Content []struct {
					Type  string `json:"type"`
					Input struct {
						Targets any            `json:"targets"`
						Action  map[string]any `json:"action"`
					} `json:"input"`
				} `json:"content"`
			}
			if err := json.UnmarshalRead(resp.Body, &result); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			for _, block := range result.Content {
				if block.Type != "tool_use" {
					continue
				}
				if _, ok := block.Input.Targets.([]any); !ok {
					t.Errorf("targets = %#v, want a list", block.Input.Targets)
				}
				if block.Input.Action["kind"] != "full" {
					t.Errorf("action = %v, want kind full", block.Input.Action)
				}
				return
			}
			t.Fatalf("no tool_use block: %+v", result.Content)
		})
	}
}
