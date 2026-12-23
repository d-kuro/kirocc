package reqconv

import (
	"log/slog"
	"maps"
	"slices"
	"strings"
)

// unsupportedKeywords lists JSON Schema keywords that Kiro API rejects.
var unsupportedKeywords = map[string]struct{}{
	"additionalProperties":  {},
	"$schema":               {},
	"propertyNames":         {},
	"default":               {},
	"exclusiveMinimum":      {},
	"exclusiveMaximum":      {},
	"$defs":                 {},
	"$ref":                  {},
	"patternProperties":     {},
	"if":                    {},
	"then":                  {},
	"else":                  {},
	"dependentRequired":     {},
	"dependentSchemas":      {},
	"prefixItems":           {},
	"unevaluatedProperties": {},
	"unevaluatedItems":      {},
	"contentMediaType":      {},
	"contentEncoding":       {},
	"format":                {},
	"pattern":               {},
	"minLength":             {},
	"maxLength":             {},
	"minimum":               {},
	"maximum":               {},
	"minItems":              {},
	"maxItems":              {},
	"uniqueItems":           {},
	"multipleOf":            {},
	"not":                   {},
}

// maxSchemaDepth is how many schemas may nest before the rest is replaced by an
// empty schema, which accepts any value. Merging copies a schema's properties
// once per level, so this also keeps the cost proportional to the schema's size.
const maxSchemaDepth = 64

// SanitizeJSONSchema recursively removes fields that Kiro API rejects.
func SanitizeJSONSchema(schema map[string]any) map[string]any {
	return sanitizeSchema(schema, 0)
}

func sanitizeSchema(schema map[string]any, depth int) map[string]any {
	if schema == nil || depth == maxSchemaDepth {
		return map[string]any{}
	}

	result := make(map[string]any, len(schema))

	// First pass: process all non-combinator keys.
	for key, value := range schema {
		if _, drop := unsupportedKeywords[key]; drop {
			continue
		}
		switch key {
		case "const":
			result["enum"] = []any{value}
		case "required":
			if arr, ok := value.([]any); ok && len(arr) == 0 {
				continue
			}
			result[key] = value
		case "properties":
			props, ok := value.(map[string]any)
			if !ok {
				result[key] = value
				continue
			}
			// The keys are parameter names, not JSON Schema keywords.
			sanitized := make(map[string]any, len(props))
			for name, def := range props {
				sanitized[name] = sanitizeValue(def, depth+1)
			}
			result[key] = sanitized
		case "anyOf", "oneOf", "allOf":
			// Handled in second pass.
		default:
			if arr, ok := value.([]any); ok {
				result[key] = sanitizeValues(arr, depth+1)
			} else {
				result[key] = sanitizeValue(value, depth+1)
			}
		}
	}

	// Second pass: apply combinators last so they deterministically override.
	// Every branch is sanitized once, here; merging works on the results.
	for _, key := range []string{"anyOf", "oneOf"} {
		arr, _ := schema[key].([]any)
		if len(arr) == 0 {
			continue
		}
		branches := sanitizeValues(arr, depth+1)
		if merged := flattenEnumBranches(branches); merged != nil {
			maps.Copy(result, merged)
			continue
		}
		nonNull := dropNullBranches(branches)
		if len(nonNull) == 1 {
			if m, ok := nonNull[0].(map[string]any); ok {
				maps.Copy(result, m)
			}
		} else if merged := mergeBranches(nonNull); merged != nil {
			// Keep every branch instead of silently using the first one. A widened
			// (untyped) merge must also drop a sibling "type", or it would re-narrow the schema.
			if _, typed := merged["type"]; !typed {
				delete(result, "type")
			}
			maps.Copy(result, merged)
		}
	}
	if arr, ok := schema["allOf"].([]any); ok {
		required := []any{result["required"]}
		for _, branch := range sanitizeValues(arr, depth+1) {
			if m, ok := branch.(map[string]any); ok {
				// Deep-merge properties/required instead of letting a later
				// branch's "properties" replace an earlier one wholesale.
				mergeObjectInto(result, m)
				required = append(required, m["required"])
			}
		}
		if union := unionRequired(required); len(union) > 0 {
			result["required"] = union
		}
	}

	return result
}

// sanitizeValue sanitizes value if it is a schema and returns it as is otherwise.
func sanitizeValue(value any, depth int) any {
	if m, ok := value.(map[string]any); ok {
		return sanitizeSchema(m, depth)
	}
	return value
}

func sanitizeValues(values []any, depth int) []any {
	sanitized := make([]any, len(values))
	for i, v := range values {
		sanitized[i] = sanitizeValue(v, depth)
	}
	return sanitized
}

// EnsureObjectRoot wraps a sanitized schema in an object envelope if its root
// type is not "object". Call this on the final schema passed to Kiro, not during
// recursive sanitization of nested properties.
//
// Kiro/Bedrock rejects any tool whose inputSchema.json.type is not "object":
//
//	ValidationException: The value at toolConfig.tools.0.toolSpec.inputSchema.json.type
//	must be one of the following: object. reason: TOOL_SCHEMA_INVALID
//
// Anthropic's API has no such constraint, so clients (including Claude Code's
// built-in tools like WebSearch) may send schemas with type:"string" or no type
// at all. This wrapper satisfies the validation without altering semantics for
// the model.
func EnsureObjectRoot(schema map[string]any) map[string]any {
	if len(schema) == 0 {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	t, _ := schema["type"].(string)
	if t == "object" {
		return schema
	}
	if t == "" {
		// No type declared — add it rather than wrapping.
		schema["type"] = "object"
		return schema
	}
	// Non-object type: wrap in an object envelope.
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"input": schema,
		},
	}
}

// dropNullBranches returns branches that are not {type: "null"}.
func dropNullBranches(branches []any) []any {
	var result []any
	for _, b := range branches {
		m, ok := b.(map[string]any)
		if !ok || m["type"] != "null" {
			result = append(result, b)
		}
	}
	return result
}

// flattenEnumBranches merges sanitized anyOf/oneOf branches when all branches have enum values.
// Returns a merged schema with combined enum, or nil if not all branches are enum-based.
func flattenEnumBranches(branches []any) map[string]any {
	if len(branches) == 0 {
		return nil
	}
	var allEnums []any
	var typ string
	typConsistent := true
	for _, branch := range branches {
		m, ok := branch.(map[string]any)
		if !ok {
			return nil
		}
		arr, ok := m["enum"].([]any)
		if !ok {
			return nil
		}
		allEnums = append(allEnums, arr...)
		if t, ok := m["type"].(string); ok {
			if typ == "" {
				typ = t
			} else if typ != t {
				typConsistent = false
			}
		} else {
			typConsistent = false
		}
	}
	merged := map[string]any{"enum": allEnums}
	if typ != "" && typConsistent {
		merged["type"] = typ
	}
	return merged
}

// mergeBranches approximates sanitized alternatives without retaining only the first branch.
// Objects union their properties and intersect required keys; shared properties are
// merged recursively. A shared primitive type is retained, while mixed types are
// widened and described for the model. This necessarily loses union constraints.
func mergeBranches(branches []any) map[string]any {
	var sanitized []map[string]any
	for _, b := range branches {
		m, ok := b.(map[string]any)
		if !ok {
			return nil
		}
		sanitized = append(sanitized, m)
	}
	if len(sanitized) == 0 {
		return nil
	}
	types := map[string]bool{}
	for _, s := range sanitized {
		t, _ := s["type"].(string)
		if t == "" && s["properties"] != nil {
			t = "object"
		}
		types[t] = true
	}
	if len(types) == 1 {
		var only string
		for t := range types {
			only = t
		}
		result := map[string]any{}
		if only == "object" {
			defs := map[string][]any{}
			for _, s := range sanitized {
				mergeObjectInto(result, s)
				if props, ok := s["properties"].(map[string]any); ok {
					for name, def := range props {
						defs[name] = append(defs[name], def)
					}
				}
			}
			// A property defined by several branches (a discriminator such as kind: fast | full) must
			// accept every branch's value; keeping the first branch's definition would re-introduce the
			// exact truncation this merge exists to remove.
			if props, ok := result["properties"].(map[string]any); ok {
				for name, d := range defs {
					if len(d) > 1 {
						props[name] = mergePropertyDefs(d)
					}
				}
			}
			// Keep only keys every branch requires: a key required by one branch alone would make
			// the other branches' valid inputs fail.
			if req := intersectRequired(sanitized); len(req) > 0 {
				result["required"] = req
			}
			result["type"] = "object"
			return result
		}
		for _, s := range sanitized {
			for k, v := range s {
				if k == "enum" {
					continue
				}
				if _, seen := result[k]; !seen {
					result[k] = v
				}
			}
		}
		if enums := unionEnums(sanitized); enums != nil {
			result["enum"] = enums
		}
		if only != "" {
			result["type"] = only
		}
		return result
	}
	slog.Debug("schema conversion: mixed-type anyOf/oneOf widened to an untyped schema", "types", len(types))
	names := make([]string, 0, len(types))
	for t := range types {
		if t != "" {
			names = append(names, t)
		}
	}
	slices.Sort(names)
	result := map[string]any{}
	for _, s := range sanitized {
		if d, ok := s["description"].(string); ok && d != "" {
			result["description"] = d
			break
		}
	}
	if len(names) > 0 {
		note := "Accepts one of: " + strings.Join(names, ", ") + "."
		if d, ok := result["description"].(string); ok {
			note = d + " " + note
		}
		result["description"] = note
	}
	return result
}

// mergePropertyDefs merges the definitions one property has in several anyOf/oneOf branches, using
// the same rules as the branches themselves: enums unioned, one shared type kept, mixed types widened.
func mergePropertyDefs(defs []any) any {
	for _, d := range defs {
		if _, ok := d.(map[string]any); !ok {
			return defs[0]
		}
	}
	if merged := flattenEnumBranches(defs); merged != nil {
		return merged
	}
	if merged := mergeBranches(defs); merged != nil {
		return merged
	}
	return defs[0]
}

// mergeObjectInto merges src into dst: properties are unioned (existing keys kept), other keys are
// copied when absent. It leaves "required" to the caller, since allOf unions it and anyOf intersects it.
func mergeObjectInto(dst, src map[string]any) {
	for k, v := range src {
		switch k {
		case "properties":
			props, _ := dst["properties"].(map[string]any)
			if props == nil {
				props = map[string]any{}
			}
			if sp, ok := v.(map[string]any); ok {
				for pk, pv := range sp {
					if _, exists := props[pk]; !exists {
						props[pk] = pv
					}
				}
			}
			dst["properties"] = props
		case "required":
		default:
			if _, exists := dst[k]; !exists {
				dst[k] = v
			}
		}
	}
}

// unionRequired returns the distinct strings of all lists, in order.
func unionRequired(lists []any) []any {
	seen := map[string]bool{}
	var out []any
	for _, list := range lists {
		arr, _ := list.([]any)
		for _, r := range arr {
			if s, ok := r.(string); ok && !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
	}
	return out
}

func intersectRequired(schemas []map[string]any) []any {
	count := map[string]int{}
	var order []string
	for _, s := range schemas {
		arr, _ := s["required"].([]any)
		seen := map[string]bool{}
		for _, r := range arr {
			if str, ok := r.(string); ok && !seen[str] {
				seen[str] = true
				if count[str] == 0 {
					order = append(order, str)
				}
				count[str]++
			}
		}
	}
	var out []any
	for _, k := range order {
		if count[k] == len(schemas) {
			out = append(out, k)
		}
	}
	return out
}

// unionEnums returns the union of enum values when every schema has an enum, else nil (an
// unconstrained branch means any value is allowed, so no enum may be kept).
func unionEnums(schemas []map[string]any) []any {
	var out []any
	for _, s := range schemas {
		arr, ok := s["enum"].([]any)
		if !ok {
			return nil
		}
		// Repeated values are harmless, and enum values may be non-comparable objects
		// or arrays. Match flattenEnumBranches rather than comparing interface values.
		out = append(out, arr...)
	}
	return out
}
