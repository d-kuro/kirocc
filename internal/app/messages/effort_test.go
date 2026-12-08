package messages

import (
	"context"
	"testing"

	"github.com/d-kuro/kirocc/internal/anthropic"
	"github.com/d-kuro/kirocc/internal/models"
)

func TestResolveEffort(t *testing.T) {
	tests := []struct {
		name         string
		kiroModel    string
		effort       string // request output_config.effort
		thinking     bool   // resolved thinking flag (type/[1m])
		want         string
		thinkingType string // request thinking.type ("" = absent)
	}{
		// Explicit effort passes through (validated against the model enum).
		{"explicit max on opus-5", "claude-opus-5", "max", false, "max", ""},
		{"explicit xhigh on opus-5", "claude-opus-5", "xhigh", true, "xhigh", ""},
		{"explicit max on opus-4.8", "claude-opus-4.8", "max", false, "max", ""},
		{"explicit xhigh on opus-4.8", "claude-opus-4.8", "xhigh", true, "xhigh", ""},
		{"explicit xhigh clamps on sonnet-4.6", "claude-sonnet-4.6", "xhigh", false, "max", ""},
		// sonnet-5 is the first Sonnet with a 5-value enum: xhigh is honored, not clamped.
		{"explicit xhigh honored on sonnet-5", "claude-sonnet-5", "xhigh", false, "xhigh", ""},
		{"explicit high on sonnet-5", "claude-sonnet-5", "high", false, "high", ""},
		// fable-5.1 shares the 5-value enum: xhigh is honored, not clamped.
		{"explicit xhigh honored on fable-5.1", "claude-fable-5.1", "xhigh", false, "xhigh", ""},
		{"explicit xhigh honored on fable-5.2", "claude-fable-5.2", "xhigh", false, "xhigh", ""},
		{"explicit xhigh honored on opus-5.5", "claude-opus-5.5", "xhigh", false, "xhigh", ""},
		{"explicit xhigh honored on sonnet-5.5", "claude-sonnet-5.5", "xhigh", false, "xhigh", ""},
		{"explicit high on fable-5.1", "claude-fable-5.1", "high", false, "high", ""},
		{"explicit high on fable-5.2", "claude-fable-5.2", "high", false, "high", ""},
		{"explicit high on opus-5.5", "claude-opus-5.5", "high", false, "high", ""},
		{"explicit high on sonnet-5.5", "claude-sonnet-5.5", "high", false, "high", ""},

		// No effort + no thinking: nothing sent.
		{"no effort no thinking", "claude-opus-4.8", "", false, "", ""},

		// No effort but thinking enabled: fall back to the default effort so the
		// reasoning request still reaches the backend natively.
		{"thinking only, effort-capable opus-5", "claude-opus-5", "", true, models.EffortMedium, ""},
		{"thinking only, effort-capable opus-4.8", "claude-opus-4.8", "", true, models.EffortMedium, ""},
		{"thinking only, effort-capable sonnet-4.6", "claude-sonnet-4.6", "", true, models.EffortMedium, ""},

		// Thinking enabled but model has no effort schema: cannot express it, omit.
		{"thinking only, unsupported model", "claude-opus-4.5", "", true, "", ""},

		// Explicit effort wins even when thinking is also enabled.
		{"explicit low beats thinking default", "claude-opus-4.8", "low", true, "low", ""},

		// Invalid effort value is dropped; thinking default does NOT rescue an
		// explicitly-bad value (the explicit value was unrecognized, so we omit).
		{"invalid effort dropped despite thinking", "claude-opus-4.8", "bogus", true, "", ""},

		// GPT 5.6 (reasoning style): enabled/absent omit the field so the
		// backend default (high) applies — never downgraded to medium.
		{"gpt absent thinking omits effort", "gpt-5.6-sol", "", false, "", ""},
		{"gpt enabled thinking omits effort (backend default high)", "gpt-5.6-sol", "", true, "", ""},
		// Explicit effort still honored.
		{"gpt explicit xhigh", "gpt-5.6-sol", "xhigh", false, "xhigh", ""},
		{"gpt explicit low with thinking", "gpt-5.6-terra", "low", true, "low", ""},
		// disabled → none, and it wins over explicit effort.
		{name: "gpt disabled maps to none", kiroModel: "gpt-5.6-sol", thinkingType: anthropic.ThinkingTypeDisabled, want: "none"},
		{name: "gpt disabled beats explicit effort", kiroModel: "gpt-5.6-luna", effort: "high", thinkingType: anthropic.ThinkingTypeDisabled, want: "none"},
		// Claude models never receive none: disabled just means no thinking fallback.
		{name: "claude disabled does not map to none", kiroModel: "claude-opus-4.8", thinkingType: anthropic.ThinkingTypeDisabled, want: ""},

		// Auto: backend selects the model, so effort is always dropped — even
		// when thinking is enabled (which would otherwise try a default effort).
		{name: "auto explicit effort dropped", kiroModel: "auto", effort: "high", want: ""},
		{name: "auto thinking only drops effort", kiroModel: "auto", thinking: true, want: ""},
		{name: "auto no intent drops effort", kiroModel: "auto", want: ""},
		{name: "auto claude-auto thinking drops effort", kiroModel: "claude-auto", thinking: true, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &anthropic.Request{}
			if tt.effort != "" {
				req.OutputConfig = &anthropic.OutputConfig{Effort: tt.effort}
			}
			if tt.thinkingType != "" {
				req.Thinking = &anthropic.ThinkingConfig{Type: tt.thinkingType}
			}
			got := resolveEffort(context.Background(), tt.kiroModel, req, tt.thinking)
			if got != tt.want {
				t.Errorf("resolveEffort(%q, effort=%q, thinking=%v) = %q, want %q",
					tt.kiroModel, tt.effort, tt.thinking, got, tt.want)
			}
		})
	}
}
