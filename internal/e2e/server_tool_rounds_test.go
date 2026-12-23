//go:build e2e

package e2e

import (
	"context"
	"strings"
	"testing"

	"github.com/d-kuro/kirocc/internal/anthropic"
	"github.com/d-kuro/kirocc/internal/kiroclient"
	"github.com/d-kuro/kirocc/internal/kiroproto"
	"github.com/d-kuro/kirocc/internal/server"
	"github.com/d-kuro/kirocc/internal/websearch"
)

// recordingClient records the payloads sent to Kiro.
type recordingClient struct {
	kiroclient.Client
	payloads []*kiroproto.Payload
}

func (c *recordingClient) GenerateAssistantResponse(ctx context.Context, token string, payload *kiroproto.Payload, region string) (*kiroclient.Response, error) {
	c.payloads = append(c.payloads, payload)
	return c.Client.GenerateAssistantResponse(ctx, token, payload, region)
}

// openings answers a query that names a building. The facts and pages are real,
// because models refuse to repeat results that look made up.
var openings = searchStub{
	"Oslo Opera House": {Title: "Oslo Opera House", URL: "https://en.wikipedia.org/wiki/Oslo_Opera_House", Snippet: "The Oslo Opera House opened on 12 April 2008."},
	"Grieg Hall":       {Title: "Grieg Hall", URL: "https://en.wikipedia.org/wiki/Grieg_Hall", Snippet: "Grieg Hall in Bergen opened in May 1978."},
}

type searchStub map[string]websearch.Result

func (searchStub) Name() string { return "stub" }

func (s searchStub) Search(_ context.Context, q websearch.Query) ([]websearch.Result, error) {
	var results []websearch.Result
	for subject, result := range s {
		if strings.Contains(strings.ToLower(q.Text), strings.ToLower(subject)) {
			results = append(results, result)
		}
	}
	return results, nil
}

var webSearchTool = map[string]any{"type": "web_search_20250305", "name": "web_search"}

func TestE2E_ServerTools_SeveralCallsInOneRound(t *testing.T) {
	client := &recordingClient{Client: newRealClient()}
	url := newRealServerWith(t, client, server.WithWebSearch(openings, 3))
	result := postForResult(t, url, map[string]any{
		"model": "claude-sonnet-5", "max_tokens": 4000, "tools": []any{webSearchTool},
		"messages": []any{map[string]any{"role": "user", "content": "In which years did the Oslo Opera House and Grieg Hall open? Search for each building separately, and make both web_search calls in parallel in the same turn. Then reply with both years."}},
	})
	var searches int
	for _, block := range result.Content.Blocks {
		if block.Type == anthropic.BlockTypeServerToolUse {
			searches++
		}
	}
	calls := len(client.payloads)
	t.Logf("searches = %d, Kiro calls = %d", searches, calls)
	if searches != 2 || calls != 2 {
		t.Errorf("searches = %d in %d Kiro calls, want 2 in 2", searches, calls)
	}
	reply := result.Content.String()
	for _, year := range []string{"2008", "1978"} {
		if !strings.Contains(reply, year) {
			t.Errorf("reply %q does not have %s", reply, year)
		}
	}
}

func TestE2E_ServerTools_MaxTokensAcrossRounds(t *testing.T) {
	// Round 1 takes about 600 tokens. A second round with the full limit would go
	// over it.
	const maxTokens = 2000
	client := &recordingClient{Client: newRealClient()}
	url := newRealServerWith(t, client, server.WithWebSearch(openings, 3))
	result := postForResult(t, url, map[string]any{
		"model": "claude-sonnet-4-6", "max_tokens": maxTokens, "tools": []any{webSearchTool},
		"messages": []any{map[string]any{"role": "user", "content": "First write the numbers from 1 to 150 in English words, one per line. Then call web_search once for the year the Oslo Opera House opened. After the result, write the year and then the numbers from 1 to 2000 in English words, one per line. Do not stop early."}},
	})
	calls := len(client.payloads)
	t.Logf("output_tokens = %d, Kiro calls = %d", result.Usage.OutputTokens, calls)
	if calls < 2 {
		t.Fatalf("Kiro calls = %d, want at least 2", calls)
	}
	first, second := client.payloads[0].AdditionalModelRequestFields.MaxTokens, client.payloads[1].AdditionalModelRequestFields.MaxTokens
	t.Logf("max_tokens = %d, then %d", first, second)
	if first != maxTokens || second >= first {
		t.Errorf("max_tokens = %d, then %d, want %d and then less", first, second, maxTokens)
	}
	if result.StopReason != "max_tokens" {
		t.Errorf("stop_reason = %q, want max_tokens", result.StopReason)
	}
	if got := result.Usage.OutputTokens; got > maxTokens {
		t.Errorf("output_tokens = %d, want at most %d", got, maxTokens)
	}
}
