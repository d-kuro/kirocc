package server

import (
	"strings"
	"testing"
)

func TestE2E_EmptyVisibleEndTurn_LogsDiagnostics(t *testing.T) {
	logs := setupCaptureTest(t)
	client := &multiResponseClient{responses: [][]any{{
		"reasoningContentEvent", mustJSON(map[string]string{"text": "secret plan text"}),
		"metadataEvent", mustJSON(map[string]string{"stopReason": "END_TURN"}),
	}}}
	srv := newE2EServerWithClient(t, client)
	defer srv.Close()

	for _, stream := range []string{"true", "false"} {
		t.Run("stream="+stream, func(t *testing.T) {
			logs.Reset()
			resp := postMessages(t, srv.URL, `{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}],"stream":`+stream+`}`)
			_ = resp.Body.Close()

			var detected string
			for line := range strings.SplitSeq(logs.String(), "\n") {
				if strings.Contains(line, "empty visible end_turn detected") {
					detected = line
					break
				}
			}
			if detected == "" {
				t.Fatalf("no empty visible end_turn log: %s", logs.String())
			}
			if !strings.Contains(detected, `"upstream_stop_reason":"END_TURN"`) {
				t.Errorf("log lacks upstream_stop_reason: %s", detected)
			}
			if !strings.Contains(detected, `"thinking_from_tags":false`) {
				t.Errorf("log lacks thinking_from_tags: %s", detected)
			}
			if strings.Contains(detected, "secret plan text") {
				t.Errorf("log leaks reasoning content: %s", detected)
			}
		})
	}
}
