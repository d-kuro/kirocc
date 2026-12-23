package models

import "slices"

// Effort levels accepted by output_config.effort, ordered low → high.
const (
	EffortLow    = "low"
	EffortMedium = "medium"
	EffortHigh   = "high"
	EffortXHigh  = "xhigh"
	EffortMax    = "max"
)

// EffortNone disables reasoning on models whose enum lists it (GPT 5.6 family).
// Deliberately NOT in effortRank: it is not a rankable level, and adding it
// there would make ResolveEffort clamp "none" to "max" on Claude models.
const EffortNone = "none"

// effortRank is the global low→high ordering of rankable effort levels.
// Model-specific unranked values such as "none" are accepted only through the
// capability's explicit enum.
var effortRank = map[string]int{
	EffortLow:    0,
	EffortMedium: 1,
	EffortHigh:   2,
	EffortXHigh:  3,
	EffortMax:    4,
}

// Values of thinking.type that Kiro's model schemas list. There is no budget
// variant ("enabled"): adaptive is the only way to switch thinking on.
const (
	ThinkingAdaptive = "adaptive"
	ThinkingDisabled = "disabled"
)

// modelCapability describes the additionalModelRequestFields a model accepts.
type modelCapability struct {
	// reasoning marks the GPT 5.6 reasoning-style family; see IsReasoningModel.
	reasoning bool
	levels    []string
	// thinking lists the accepted thinking.type values. Empty means the model
	// has no thinking field.
	thinking []string
	// maxTokens reports whether the model has a max_tokens field.
	maxTokens bool
}

var (
	fullEffortLevels      = []string{EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax}
	standardEffortLevels  = []string{EffortLow, EffortMedium, EffortHigh, EffortMax}
	reasoningEffortLevels = []string{EffortNone, EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax}

	optionalThinking = []string{ThinkingAdaptive, ThinkingDisabled}
	// alwaysThinking models answer thinking.type "disabled" with a 400.
	alwaysThinking = []string{ThinkingAdaptive}
)

// modelCapabilities is the single source of truth for the wire schema and the
// accepted effort and thinking values of each upstream model. Models absent
// from this table support neither, unless the discovered catalog lists them.
var modelCapabilities = map[string]modelCapability{
	// 5-value enum (includes xhigh).
	"claude-opus-5":     {levels: fullEffortLevels, thinking: optionalThinking, maxTokens: true},
	"claude-opus-4.8":   {levels: fullEffortLevels, thinking: optionalThinking, maxTokens: true},
	"claude-opus-4.7":   {levels: fullEffortLevels, thinking: optionalThinking, maxTokens: true},
	"claude-fable-5.1":  {levels: fullEffortLevels, thinking: alwaysThinking, maxTokens: true},
	"claude-fable-5.2":  {levels: fullEffortLevels, thinking: alwaysThinking, maxTokens: true},
	"claude-opus-5.5":   {levels: fullEffortLevels, thinking: alwaysThinking, maxTokens: true},
	"claude-sonnet-5.5": {levels: fullEffortLevels, thinking: alwaysThinking, maxTokens: true},
	"claude-haiku-5.5":  {levels: fullEffortLevels, thinking: optionalThinking, maxTokens: true},
	"claude-sonnet-5":   {levels: fullEffortLevels, thinking: optionalThinking, maxTokens: true},
	// 4-value enum (no xhigh).
	"claude-opus-4.6":      {levels: standardEffortLevels, thinking: optionalThinking, maxTokens: true},
	"claude-sonnet-4.6":    {levels: standardEffortLevels, thinking: optionalThinking, maxTokens: true},
	"claude-opus-4.6-1m":   {levels: standardEffortLevels, thinking: optionalThinking, maxTokens: true},
	"claude-sonnet-4.6-1m": {levels: standardEffortLevels, thinking: optionalThinking, maxTokens: true},
	// GPT 5.6 family: 6-value enum including none (reasoning.effort schema).
	"gpt-5.6-sol":   {reasoning: true, levels: reasoningEffortLevels},
	"gpt-5.6-terra": {reasoning: true, levels: reasoningEffortLevels},
	"gpt-5.6-luna":  {reasoning: true, levels: reasoningEffortLevels},
	// Auto: backend selects the model, bypasses all effort/thinking.
	"auto": {levels: nil},
}

// IsReasoningModel reports whether the resolved Kiro model belongs to a
// reasoning-style family (GPT 5.6). These models share a bundle of behaviors:
// the reasoning.effort wire schema (instead of output_config.effort) and opaque
// redacted_thinking blobs that trail tool_use and must be drained and replayed.
// Unknown models are Claude-compatible (false).
func IsReasoningModel(kiroModel string) bool {
	return modelCapabilities[kiroModel].reasoning
}

// capabilityOf returns what the given Kiro model accepts. It falls back to the
// discovered catalog so a model launched after this build still gets its effort
// and thinking forwarded instead of silently dropped. Discovery only records
// the Claude-style schema, so a derived capability is never a reasoning model.
// An unknown model yields the zero value, which supports nothing.
func capabilityOf(kiroModel string) modelCapability {
	if capability, ok := modelCapabilities[kiroModel]; ok {
		return capability
	}
	return catalogCapability(kiroModel)
}

// SupportsThinking reports whether the given Kiro model accepts thinkingType as
// its thinking.type.
func SupportsThinking(kiroModel, thinkingType string) bool {
	return slices.Contains(capabilityOf(kiroModel).thinking, thinkingType)
}

// minMaxTokens is the smallest max_tokens Kiro accepts; a lower value is a 400.
const minMaxTokens = 1024

// ResolveMaxTokens returns the max_tokens to send for the given Kiro model, or 0
// (field omitted) when none was requested or the model answers the field with a
// 400. A value under Kiro's minimum is raised to it, which still bounds what is
// generated and billed.
func ResolveMaxTokens(kiroModel string, requested int) int {
	if requested <= 0 || !capabilityOf(kiroModel).maxTokens {
		return 0
	}
	return max(requested, minMaxTokens)
}

// ResolveEffort returns the effort level to send for the given Kiro model.
//
// It returns "" (effort omitted) when: no effort was requested, the model does
// not support effort, or the requested string is not a recognized effort level —
// typos and arbitrary values like "enabled" are dropped, never promoted. A valid
// level the model doesn't list maps to the model's highest supported tier; in
// practice the only such gap is "xhigh" on 4-value models, which kiro.dev treats
// as the top tier ("max").
func ResolveEffort(kiroModel, requested string) string {
	if requested == "" {
		return ""
	}
	levels := capabilityOf(kiroModel).levels
	// A capability that reports no effort levels does not support effort at
	// all. The `auto` SKU is one such model: the backend selects the model and
	// its capabilities, so any effort request is dropped, never guessed.
	if len(levels) == 0 {
		return ""
	}
	// Enum membership wins: accepts model-specific values like "none" that
	// are not rankable levels.
	if slices.Contains(levels, requested) {
		return requested
	}
	if _, valid := effortRank[requested]; !valid {
		return "" // unrecognized value: drop rather than guess.
	}
	return levels[len(levels)-1]
}
