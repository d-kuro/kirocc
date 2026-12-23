package messages

import "testing"

func TestLocalMaxTokens(t *testing.T) {
	tests := []struct {
		name      string
		kiroModel string
		requested int
		want      int
	}{
		{name: "enforced by Kiro", kiroModel: "claude-sonnet-5", requested: 32000},
		{name: "below Kiro's minimum", kiroModel: "claude-sonnet-5", requested: 100, want: 100},
		{name: "model without the field", kiroModel: "claude-haiku-4.5", requested: 32000, want: 32000},
		{name: "not requested", kiroModel: "claude-sonnet-5"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := localMaxTokens(tt.kiroModel, tt.requested); got != tt.want {
				t.Errorf("localMaxTokens(%q, %d) = %d, want %d", tt.kiroModel, tt.requested, got, tt.want)
			}
		})
	}
}
