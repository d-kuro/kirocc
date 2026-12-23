package messages

import (
	"testing"

	"github.com/d-kuro/kirocc/internal/anthropic"
)

func TestResolveEffort(t *testing.T) {
	tests := []struct {
		name         string
		kiroModel    string
		effort       string // request output_config.effort
		thinkingType string // request thinking.type ("" = absent)
		want         string
	}{
		// The per-model enums are covered by models.TestResolveEffort.
		{name: "explicit effort passes through", kiroModel: "claude-opus-5", effort: "max", want: "max"},
		{name: "unsupported level clamps", kiroModel: "claude-sonnet-4.6", effort: "xhigh", want: "max"},
		{name: "unrecognized effort dropped", kiroModel: "claude-opus-4.8", effort: "bogus"},

		// Without an explicit effort nothing is sent, thinking or not: the
		// backend applies the model's own default.
		{name: "no effort", kiroModel: "claude-opus-4.8"},
		{name: "thinking enabled without effort", kiroModel: "claude-opus-4.8", thinkingType: anthropic.ThinkingTypeEnabled},

		// Effort and thinking are independent fields on Claude models.
		{name: "effort kept when thinking is disabled", kiroModel: "claude-opus-4.8", effort: "low", thinkingType: anthropic.ThinkingTypeDisabled, want: "low"},
		{name: "claude disabled does not map to none", kiroModel: "claude-opus-4.8", thinkingType: anthropic.ThinkingTypeDisabled},

		// GPT 5.6 (reasoning style): disabled is expressed as effort "none" and
		// wins over an explicit effort.
		{name: "gpt no effort", kiroModel: "gpt-5.6-sol"},
		{name: "gpt enabled thinking omits effort", kiroModel: "gpt-5.6-sol", thinkingType: anthropic.ThinkingTypeEnabled},
		{name: "gpt explicit xhigh", kiroModel: "gpt-5.6-sol", effort: "xhigh", want: "xhigh"},
		{name: "gpt explicit low with thinking", kiroModel: "gpt-5.6-terra", effort: "low", thinkingType: anthropic.ThinkingTypeEnabled, want: "low"},
		{name: "gpt disabled maps to none", kiroModel: "gpt-5.6-sol", thinkingType: anthropic.ThinkingTypeDisabled, want: "none"},
		{name: "gpt disabled beats explicit effort", kiroModel: "gpt-5.6-luna", effort: "high", thinkingType: anthropic.ThinkingTypeDisabled, want: "none"},

		// Auto: the backend selects the model, so effort is always dropped.
		{name: "auto explicit effort dropped", kiroModel: "auto", effort: "high"},
		{name: "auto thinking", kiroModel: "auto", thinkingType: anthropic.ThinkingTypeEnabled},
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
			got := resolveEffort(t.Context(), tt.kiroModel, req)
			if got != tt.want {
				t.Errorf("resolveEffort(%q, effort=%q, thinking=%q) = %q, want %q",
					tt.kiroModel, tt.effort, tt.thinkingType, got, tt.want)
			}
		})
	}
}
