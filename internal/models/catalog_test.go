package models

import (
	"slices"
	"testing"
)

// resetCatalog clears discovered state so cases cannot leak into each other.
func resetCatalog(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { SetCatalog(nil) })
	SetCatalog(nil)
}

func TestAnthropicAlias(t *testing.T) {
	tests := []struct {
		kiro string
		want string
	}{
		{"claude-opus-4.6", "claude-opus-4-6"},
		{"claude-sonnet-4.6", "claude-sonnet-4-6"},
		{"claude-opus-5", "claude-opus-5"},
		{"claude-sonnet-5", "claude-sonnet-5"},
	}
	for _, tt := range tests {
		if got := anthropicAlias(tt.kiro); got != tt.want {
			t.Errorf("anthropicAlias(%q) = %q, want %q", tt.kiro, got, tt.want)
		}
	}
}

func TestSetCatalog_ReportsOnlyNewModels(t *testing.T) {
	resetCatalog(t)

	added := SetCatalog([]CatalogModel{
		{ID: "claude-opus-5", MaxInputTokens: 1_000_000, EffortEnum: []string{"low", "max"}},
		{ID: "claude-opus-9", MaxInputTokens: 1_000_000},
		{ID: "gpt-5.6-terra", MaxInputTokens: 272_000},
		{ID: "auto", MaxInputTokens: 1_000_000},
	})

	want := []string{"claude-opus-9"}
	if !slices.Equal(added, want) {
		t.Errorf("SetCatalog added = %v, want %v", added, want)
	}
}

func TestSetCatalog_DiscoveredModelResolves(t *testing.T) {
	resetCatalog(t)
	SetCatalog([]CatalogModel{
		{ID: "claude-opus-9", MaxInputTokens: 1_000_000, EffortEnum: []string{"low", "medium", "high", "xhigh", "max"}},
		{ID: "claude-mini-1.2", MaxInputTokens: 200_000},
	})

	tests := []struct {
		name               string
		model              string
		context1M          bool
		wantKiroModel      string
		wantThinking       bool
		wantContextWindow  int
		wantAnthropicModel string
	}{
		{
			name:               "1m model advertises 1m without enabling thinking",
			model:              "claude-opus-9",
			wantKiroModel:      "claude-opus-9",
			wantContextWindow:  ThinkingContextWindowSize,
			wantAnthropicModel: "claude-opus-9[1m]",
		},
		{
			name:               "1m alias is exact-matched so the suffix does not opt into thinking",
			model:              "claude-opus-9[1m]",
			wantKiroModel:      "claude-opus-9",
			wantContextWindow:  ThinkingContextWindowSize,
			wantAnthropicModel: "claude-opus-9[1m]",
		},
		{
			name:               "context1M header advertises 1m without enabling thinking",
			model:              "claude-opus-9",
			context1M:          true,
			wantKiroModel:      "claude-opus-9",
			wantContextWindow:  ThinkingContextWindowSize,
			wantAnthropicModel: "claude-opus-9[1m]",
		},
		{
			name:               "dotted SKU resolves to the dashed anthropic alias",
			model:              "claude-mini-1.2",
			wantKiroModel:      "claude-mini-1.2",
			wantContextWindow:  200_000,
			wantAnthropicModel: "claude-mini-1-2",
		},
		{
			name:               "dashed alias resolves to the dotted SKU",
			model:              "claude-mini-1-2",
			wantKiroModel:      "claude-mini-1.2",
			wantContextWindow:  200_000,
			wantAnthropicModel: "claude-mini-1-2",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotModel, gotThinking, gotWindow, gotAnthropic := Resolve(tt.model, tt.context1M)
			if gotModel != tt.wantKiroModel {
				t.Errorf("kiroModel = %q, want %q", gotModel, tt.wantKiroModel)
			}
			if gotThinking != tt.wantThinking {
				t.Errorf("thinking = %v, want %v", gotThinking, tt.wantThinking)
			}
			if gotWindow != tt.wantContextWindow {
				t.Errorf("contextWindowSize = %d, want %d", gotWindow, tt.wantContextWindow)
			}
			if gotAnthropic != tt.wantAnthropicModel {
				t.Errorf("anthropicModel = %q, want %q", gotAnthropic, tt.wantAnthropicModel)
			}
		})
	}
}

// The catalog advertises 1M input for claude-sonnet-4.6, but kirocc deliberately
// routes bare sonnet-4.6 to the 200k window and only switches to the -1m SKU on
// an explicit 1M opt-in. Discovery must not quietly change that.
func TestSetCatalog_BuiltinsWin(t *testing.T) {
	resetCatalog(t)
	SetCatalog([]CatalogModel{
		{ID: "claude-sonnet-4.6", MaxInputTokens: 1_000_000, EffortEnum: []string{"low", "max"}},
	})

	kiroModel, thinking, window, anthropicModel := Resolve("claude-sonnet-4-6", false)
	if kiroModel != "claude-sonnet-4.6" || thinking || window != DefaultContextWindowSize || anthropicModel != "claude-sonnet-4-6" {
		t.Errorf("Resolve(claude-sonnet-4-6) = (%q, %v, %d, %q), want (claude-sonnet-4.6, false, %d, claude-sonnet-4-6)",
			kiroModel, thinking, window, anthropicModel, DefaultContextWindowSize)
	}

	// The built-in 4-value enum must still clamp xhigh, not adopt the 2-value
	// enum from the catalog.
	if got := ResolveEffort("claude-sonnet-4.6", "xhigh"); got != EffortMax {
		t.Errorf("ResolveEffort(claude-sonnet-4.6, xhigh) = %q, want %q", got, EffortMax)
	}
}

func TestSetCatalog_EnvOverrideBeatsDiscovery(t *testing.T) {
	resetCatalog(t)
	t.Setenv("KIROCC_MODEL_MAPPINGS", `[{"anthropic":"claude-opus-9","kiro":"claude-pinned","context_window_size":200000}]`)
	SetCatalog([]CatalogModel{{ID: "claude-opus-9", MaxInputTokens: 1_000_000}})

	kiroModel, _, window, _ := Resolve("claude-opus-9", false)
	if kiroModel != "claude-pinned" || window != 200_000 {
		t.Errorf("Resolve(claude-opus-9) = (%q, %d), want (claude-pinned, 200000)", kiroModel, window)
	}
}

func TestSetCatalog_EffortFallback(t *testing.T) {
	resetCatalog(t)
	SetCatalog([]CatalogModel{
		{ID: "claude-opus-9", MaxInputTokens: 1_000_000, EffortEnum: []string{EffortLow, EffortMedium, EffortHigh, EffortMax}},
		{ID: "claude-plain-1", MaxInputTokens: 200_000},
	})

	tests := []struct {
		name      string
		kiroModel string
		requested string
		want      string
	}{
		{"discovered enum honoured", "claude-opus-9", "high", "high"},
		{"discovered enum clamps missing xhigh", "claude-opus-9", "xhigh", EffortMax},
		{"unrecognized value still dropped", "claude-opus-9", "turbo", ""},
		{"model without effort schema drops effort", "claude-plain-1", "high", ""},
		{"model absent from catalog drops effort", "claude-absent", "high", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ResolveEffort(tt.kiroModel, tt.requested); got != tt.want {
				t.Errorf("ResolveEffort(%q, %q) = %q, want %q", tt.kiroModel, tt.requested, got, tt.want)
			}
		})
	}
}

func TestSetCatalog_ThinkingFallback(t *testing.T) {
	resetCatalog(t)
	SetCatalog([]CatalogModel{
		{ID: "claude-opus-9", ThinkingTypes: []string{ThinkingAdaptive}},
		{ID: "claude-plain-1"},
		// The built-in row accepts disabled; a narrower catalog row must not win.
		{ID: "claude-sonnet-5", ThinkingTypes: []string{ThinkingAdaptive}},
	})

	tests := []struct {
		name         string
		kiroModel    string
		thinkingType string
		want         bool
	}{
		{"discovered type accepted", "claude-opus-9", ThinkingAdaptive, true},
		{"type outside the discovered enum rejected", "claude-opus-9", ThinkingDisabled, false},
		{"model without thinking schema", "claude-plain-1", ThinkingAdaptive, false},
		{"model absent from catalog", "claude-absent", ThinkingAdaptive, false},
		{"built-in beats discovery", "claude-sonnet-5", ThinkingDisabled, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := SupportsThinking(tt.kiroModel, tt.thinkingType); got != tt.want {
				t.Errorf("SupportsThinking(%q, %q) = %v, want %v", tt.kiroModel, tt.thinkingType, got, tt.want)
			}
		})
	}
}

func TestResolveMaxTokens(t *testing.T) {
	resetCatalog(t)
	SetCatalog([]CatalogModel{
		{ID: "claude-opus-9", MaxTokens: true},
		{ID: "claude-plain-1"},
	})

	tests := []struct {
		name      string
		kiroModel string
		requested int
		want      int
	}{
		{"built-in", "claude-sonnet-5", 32000, 32000},
		{"built-in 1M SKU", "claude-opus-4.6-1m", 32000, 32000},
		{"Kiro's minimum", "claude-sonnet-5", 1024, 1024},
		{"below Kiro's minimum", "claude-sonnet-5", 100, 1024},
		{"not requested", "claude-sonnet-5", 0, 0},
		{"built-in without the field", "claude-haiku-4.5", 32000, 0},
		{"gpt", "gpt-5.6-sol", 32000, 0},
		{"auto", "auto", 32000, 0},
		{"discovered", "claude-opus-9", 32000, 32000},
		{"discovered without the field", "claude-plain-1", 32000, 0},
		{"model absent from catalog", "claude-absent", 32000, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ResolveMaxTokens(tt.kiroModel, tt.requested); got != tt.want {
				t.Errorf("ResolveMaxTokens(%q, %d) = %d, want %d", tt.kiroModel, tt.requested, got, tt.want)
			}
		})
	}
}

func TestSetCatalog_ListModelsIncludesDiscovered(t *testing.T) {
	resetCatalog(t)
	t.Setenv("KIROCC_MODEL_MAPPINGS", "")
	// The non-claude probe must be an ID absent from modelMapOrdered: built-in
	// non-claude entries (the gpt-5.6 family) are advertised by design, so only
	// an unknown ID proves discovery itself skipped it.
	SetCatalog([]CatalogModel{
		{ID: "claude-opus-9", MaxInputTokens: 1_000_000},
		{ID: "gpt-9-nova", MaxInputTokens: 272_000},
	})

	got := ListModels()
	ids := make([]string, 0, len(got))
	names := make(map[string]string, len(got))
	for _, m := range got {
		ids = append(ids, m.ID)
		names[m.ID] = m.DisplayName
	}
	if !slices.Contains(ids, "claude-opus-9") {
		t.Errorf("ListModels() = %v, missing claude-opus-9", ids)
	}
	// Discovered always-1M models get a [1m] alias row; it must be advertised
	// so Claude Code's picker can select the 1M context window, and labelled so
	// it does not show up as a bare suffixed ID next to the built-ins.
	if want := "claude-opus-9 (1M context)"; names["claude-opus-9[1m]"] != want {
		t.Errorf("ListModels() claude-opus-9[1m] display name = %q, want %q", names["claude-opus-9[1m]"], want)
	}
	if slices.Contains(ids, "gpt-9-nova") {
		t.Errorf("ListModels() = %v, discovery must not add non-claude models", ids)
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if seen[id] {
			t.Errorf("ListModels() returned duplicate %q", id)
		}
		seen[id] = true
	}
}

func TestSetCatalog_NilResets(t *testing.T) {
	resetCatalog(t)
	SetCatalog([]CatalogModel{{ID: "claude-opus-9", MaxInputTokens: 1_000_000}})
	if _, _, window, _ := Resolve("claude-opus-9", false); window != ThinkingContextWindowSize {
		t.Fatalf("precondition failed: window = %d", window)
	}

	SetCatalog(nil)
	kiroModel, _, window, anthropicModel := Resolve("claude-opus-9", false)
	if kiroModel != "claude-opus-9" || window != DefaultContextWindowSize || anthropicModel != "claude-opus-9" {
		t.Errorf("after reset Resolve = (%q, %d, %q), want passthrough (claude-opus-9, %d, claude-opus-9)",
			kiroModel, window, anthropicModel, DefaultContextWindowSize)
	}
}
