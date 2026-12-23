package models

import "testing"

func TestResolveEffort(t *testing.T) {
	tests := []struct {
		name      string
		kiroModel string
		requested string
		want      string
	}{
		// opus-5.5 / sonnet-5.5 / opus-5 / 4.8 / 4.7 / sonnet-5 / fable-5.1: full enum including xhigh.
		{"opus-5 xhigh", "claude-opus-5", "xhigh", "xhigh"},
		{"opus-5 max", "claude-opus-5", "max", "max"},
		{"opus-5 low", "claude-opus-5", "low", "low"},
		{"opus-4.8 xhigh", "claude-opus-4.8", "xhigh", "xhigh"},
		{"opus-4.8 max", "claude-opus-4.8", "max", "max"},
		{"opus-4.8 low", "claude-opus-4.8", "low", "low"},
		{"opus-4.7 xhigh", "claude-opus-4.7", "xhigh", "xhigh"},
		{"sonnet-5 xhigh", "claude-sonnet-5", "xhigh", "xhigh"},
		{"sonnet-5 max", "claude-sonnet-5", "max", "max"},
		{"sonnet-5 low", "claude-sonnet-5", "low", "low"},
		{"fable-5.1 xhigh", "claude-fable-5.1", "xhigh", "xhigh"},
		{"fable-5.2 xhigh", "claude-fable-5.2", "xhigh", "xhigh"},
		{"opus-5.5 xhigh", "claude-opus-5.5", "xhigh", "xhigh"},
		{"sonnet-5.5 xhigh", "claude-sonnet-5.5", "xhigh", "xhigh"},
		{"fable-5.1 max", "claude-fable-5.1", "max", "max"},
		{"fable-5.2 max", "claude-fable-5.2", "max", "max"},
		{"opus-5.5 max", "claude-opus-5.5", "max", "max"},
		{"sonnet-5.5 max", "claude-sonnet-5.5", "max", "max"},
		{"fable-5.1 low", "claude-fable-5.1", "low", "low"},
		{"fable-5.2 low", "claude-fable-5.2", "low", "low"},
		{"opus-5.5 low", "claude-opus-5.5", "low", "low"},
		{"sonnet-5.5 low", "claude-sonnet-5.5", "low", "low"},
		{"haiku-5.5 low", "claude-haiku-5.5", "low", "low"},
		{"haiku-5.5 xhigh", "claude-haiku-5.5", "xhigh", "xhigh"},

		// opus-4.6 / sonnet-4.6 family: no xhigh. xhigh downgrades to max.
		{"opus-4.6 high", "claude-opus-4.6", "high", "high"},
		{"opus-4.6 max", "claude-opus-4.6", "max", "max"},
		{"opus-4.6 xhigh downgrades to max", "claude-opus-4.6", "xhigh", "max"},
		{"sonnet-4.6 xhigh downgrades to max", "claude-sonnet-4.6", "xhigh", "max"},
		{"sonnet-4.6-1m xhigh downgrades to max", "claude-sonnet-4.6-1m", "xhigh", "max"},
		{"opus-4.6-1m medium", "claude-opus-4.6-1m", "medium", "medium"},

		// Unsupported models: effort dropped entirely.
		{"opus-4.5 unsupported", "claude-opus-4.5", "max", ""},
		{"sonnet-4.5 unsupported", "claude-sonnet-4.5", "high", ""},
		{"haiku-4.5 unsupported", "claude-haiku-4.5", "xhigh", ""},
		{"unknown model unsupported", "some-other-model", "max", ""},

		// Unrecognized effort values are dropped, NOT silently promoted to max.
		{"opus-4.8 invalid value dropped", "claude-opus-4.8", "enabled", ""},
		{"opus-4.8 typo dropped", "claude-opus-4.8", "xhgih", ""},
		{"opus-4.6 invalid value dropped", "claude-opus-4.6", "ultra", ""},
		{"opus-4.6 typo not promoted", "claude-opus-4.6", "maxx", ""},

		// Empty requested effort: nothing sent regardless of model.
		{"opus-4.8 empty", "claude-opus-4.8", "", ""},
		{"unsupported empty", "claude-opus-4.5", "", ""},

		// GPT 5.6 family: 6-value enum including none.
		{"gpt-5.6-sol none", "gpt-5.6-sol", "none", "none"},
		{"gpt-5.6-sol low", "gpt-5.6-sol", "low", "low"},
		{"gpt-5.6-sol xhigh", "gpt-5.6-sol", "xhigh", "xhigh"},
		{"gpt-5.6-sol max", "gpt-5.6-sol", "max", "max"},
		{"gpt-5.6-terra none", "gpt-5.6-terra", "none", "none"},
		{"gpt-5.6-luna high", "gpt-5.6-luna", "high", "high"},
		{"gpt-5.6-luna invalid dropped", "gpt-5.6-luna", "bogus", ""},

		// none must never leak into Claude models (would clamp to max).
		{"opus-4.8 none dropped not clamped", "claude-opus-4.8", "none", ""},
		{"sonnet-4.6 none dropped not clamped", "claude-sonnet-4.6", "none", ""},

		// Auto: backend selects the model, so effort is always dropped.
		{"auto max dropped", "auto", "max", ""},
		{"auto high dropped", "auto", "high", ""},
		{"auto medium dropped", "auto", "medium", ""},
		{"auto none dropped", "auto", "none", ""},
		{"auto empty", "auto", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ResolveEffort(tt.kiroModel, tt.requested); got != tt.want {
				t.Errorf("ResolveEffort(%q, %q) = %q, want %q", tt.kiroModel, tt.requested, got, tt.want)
			}
		})
	}
}

func TestSupportsThinking(t *testing.T) {
	tests := []struct {
		kiroModel    string
		wantAdaptive bool
		wantDisabled bool
	}{
		{"claude-opus-5", true, true},
		{"claude-sonnet-5", true, true},
		{"claude-haiku-5.5", true, true},
		{"claude-opus-4.8", true, true},
		{"claude-opus-4.7", true, true},
		{"claude-opus-4.6", true, true},
		{"claude-opus-4.6-1m", true, true},
		{"claude-sonnet-4.6", true, true},
		{"claude-sonnet-4.6-1m", true, true},
		// These always reason: the backend answers "disabled" with a 400.
		{"claude-opus-5.5", true, false},
		{"claude-sonnet-5.5", true, false},
		{"claude-fable-5.2", true, false},
		{"claude-fable-5.1", true, false},
		// No thinking field in the schema at all.
		{"claude-opus-4.5", false, false},
		{"claude-haiku-4.5", false, false},
		{"gpt-5.6-sol", false, false},
		{"auto", false, false},
		{"some-other-model", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.kiroModel, func(t *testing.T) {
			if got := SupportsThinking(tt.kiroModel, ThinkingAdaptive); got != tt.wantAdaptive {
				t.Errorf("SupportsThinking(%q, adaptive) = %v, want %v", tt.kiroModel, got, tt.wantAdaptive)
			}
			if got := SupportsThinking(tt.kiroModel, ThinkingDisabled); got != tt.wantDisabled {
				t.Errorf("SupportsThinking(%q, disabled) = %v, want %v", tt.kiroModel, got, tt.wantDisabled)
			}
			// budget-style thinking is rejected by every Kiro schema.
			if SupportsThinking(tt.kiroModel, "enabled") {
				t.Errorf("SupportsThinking(%q, enabled) = true, want false", tt.kiroModel)
			}
		})
	}
}
