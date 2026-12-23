package kiroclient

import "testing"

func TestParseAWSErrorDetails(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		wantMessage string
		wantReason  string
	}{
		{
			name:        "validation exception with reason",
			body:        `{"__type":"com.amazon.kiro.runtimeservice#ValidationException","message":"Invalid model ID.","reason":"INVALID_MODEL_ID"}`,
			wantMessage: "Invalid model ID.",
			wantReason:  "INVALID_MODEL_ID",
		},
		{
			name:        "capitalized Message field",
			body:        `{"__type":"ThrottlingException","Message":"Rate exceeded"}`,
			wantMessage: "Rate exceeded",
		},
		{
			name:        "message without reason",
			body:        `{"message":"slow down"}`,
			wantMessage: "slow down",
		},
		{name: "html body", body: "<html><body>Bad Gateway</body></html>"},
		{name: "empty body", body: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotMessage, gotReason := parseAWSErrorDetails(tt.body)
			if gotMessage != tt.wantMessage {
				t.Errorf("message = %q, want %q", gotMessage, tt.wantMessage)
			}
			if gotReason != tt.wantReason {
				t.Errorf("reason = %q, want %q", gotReason, tt.wantReason)
			}
		})
	}
}
