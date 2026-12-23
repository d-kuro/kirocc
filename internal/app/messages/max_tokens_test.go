package messages

import "testing"

func TestMaxTokens(t *testing.T) {
	tests := []struct {
		name         string
		kiroModel    string
		requested    int
		wantUpstream int
		wantLocal    int
	}{
		{name: "enforced by Kiro", kiroModel: "claude-sonnet-5", requested: 32000, wantUpstream: 32000},
		{name: "Kiro's minimum", kiroModel: "claude-sonnet-5", requested: 1024, wantUpstream: 1024},
		{name: "below Kiro's minimum", kiroModel: "claude-sonnet-5", requested: 100, wantUpstream: 1024, wantLocal: 100},
		{name: "model without the field", kiroModel: "claude-haiku-4.5", requested: 32000, wantLocal: 32000},
		{name: "gpt", kiroModel: "gpt-5.6-sol", requested: 32000, wantLocal: 32000},
		{name: "auto", kiroModel: "auto", requested: 32000, wantLocal: 32000},
		{name: "not requested", kiroModel: "claude-sonnet-5"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := upstreamMaxTokens(tt.kiroModel, tt.requested); got != tt.wantUpstream {
				t.Errorf("upstreamMaxTokens(%q, %d) = %d, want %d", tt.kiroModel, tt.requested, got, tt.wantUpstream)
			}
			if got := localMaxTokens(tt.kiroModel, tt.requested); got != tt.wantLocal {
				t.Errorf("localMaxTokens(%q, %d) = %d, want %d", tt.kiroModel, tt.requested, got, tt.wantLocal)
			}
		})
	}
}
