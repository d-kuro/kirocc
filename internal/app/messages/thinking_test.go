package messages

import (
	"testing"

	"github.com/d-kuro/kirocc/internal/anthropic"
	"github.com/d-kuro/kirocc/internal/kiroproto"
)

func TestResolveThinking(t *testing.T) {
	adaptive := &kiroproto.ThinkingConfig{Type: "adaptive"}
	disabled := &kiroproto.ThinkingConfig{Type: "disabled"}

	tests := []struct {
		name      string
		kiroModel string
		request   *anthropic.ThinkingConfig
		suffix    bool // thinking opted into by the model name's [1m] suffix
		want      *kiroproto.ThinkingConfig
	}{
		{name: "absent", kiroModel: "claude-sonnet-5"},
		{name: "adaptive", kiroModel: "claude-sonnet-5", request: &anthropic.ThinkingConfig{Type: "adaptive"}, want: adaptive},
		{
			// Kiro has no token budget; adaptive is its only "on" value.
			name:      "enabled with a budget",
			kiroModel: "claude-sonnet-5",
			request:   &anthropic.ThinkingConfig{Type: "enabled", BudgetTokens: 4096},
			want:      adaptive,
		},
		{name: "suffix", kiroModel: "claude-sonnet-4.6-1m", suffix: true, want: adaptive},
		{name: "disabled", kiroModel: "claude-sonnet-5", request: &anthropic.ThinkingConfig{Type: "disabled"}, want: disabled},
		{
			name:      "explicit disabled beats the suffix",
			kiroModel: "claude-sonnet-4.6-1m",
			request:   &anthropic.ThinkingConfig{Type: "disabled"},
			suffix:    true,
			want:      disabled,
		},
		{
			// The backend rejects "disabled" here with a 400.
			name:      "disabled on an always-thinking model",
			kiroModel: "claude-opus-5.5",
			request:   &anthropic.ThinkingConfig{Type: "disabled"},
		},
		{name: "unknown type", kiroModel: "claude-sonnet-5", request: &anthropic.ThinkingConfig{Type: "bogus"}},
		{
			name:      "display forwarded",
			kiroModel: "claude-sonnet-5",
			request:   &anthropic.ThinkingConfig{Type: "adaptive", Display: "omitted"},
			want:      &kiroproto.ThinkingConfig{Type: "adaptive", Display: "omitted"},
		},
		{
			name:      "unrecognized display dropped",
			kiroModel: "claude-sonnet-5",
			request:   &anthropic.ThinkingConfig{Type: "adaptive", Display: "bogus"},
			want:      adaptive,
		},
		{
			name:      "display is meaningless when disabled",
			kiroModel: "claude-sonnet-5",
			request:   &anthropic.ThinkingConfig{Type: "disabled", Display: "omitted"},
			want:      disabled,
		},
		{name: "model without a thinking schema", kiroModel: "claude-opus-4.5", request: &anthropic.ThinkingConfig{Type: "adaptive"}},
		{name: "gpt uses reasoning.effort instead", kiroModel: "gpt-5.6-sol", request: &anthropic.ThinkingConfig{Type: "adaptive"}},
		{name: "auto", kiroModel: "auto", request: &anthropic.ThinkingConfig{Type: "adaptive"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &anthropic.Request{Thinking: tt.request}
			got := resolveThinking(t.Context(), tt.kiroModel, req, tt.suffix)
			if (got == nil) != (tt.want == nil) || (got != nil && *got != *tt.want) {
				t.Errorf("resolveThinking(%q, %+v, suffix=%v) = %+v, want %+v",
					tt.kiroModel, tt.request, tt.suffix, got, tt.want)
			}
		})
	}
}
