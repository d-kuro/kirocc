//go:build e2e

package e2e

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/d-kuro/kirocc/internal/anthropic"
	"github.com/d-kuro/kirocc/internal/kiroclient"
	"github.com/d-kuro/kirocc/internal/kiroproto"
	"github.com/d-kuro/kirocc/internal/server"
	"github.com/d-kuro/kirocc/internal/websearch"
)

// countingClient counts the calls to Kiro.
type countingClient struct {
	kiroclient.Client
	calls atomic.Int32
}

func (c *countingClient) GenerateAssistantResponse(ctx context.Context, token string, payload *kiroproto.Payload, region string) (*kiroclient.Response, error) {
	c.calls.Add(1)
	return c.Client.GenerateAssistantResponse(ctx, token, payload, region)
}

// harborCodes answers a query about a city with that city's code, so the reply
// shows which searches ran.
type harborCodes map[string]string

func (harborCodes) Name() string { return "stub" }

func (h harborCodes) Search(_ context.Context, q websearch.Query) ([]websearch.Result, error) {
	for city, code := range h {
		if strings.Contains(strings.ToLower(q.Text), strings.ToLower(city)) {
			return []websearch.Result{{Title: city + " harbor", URL: "https://example.com/" + city, Snippet: "The harbor code of " + city + " is " + code + "."}}, nil
		}
	}
	return nil, nil
}

var webSearchTool = map[string]any{"type": "web_search_20250305", "name": "web_search"}

func TestE2E_ServerTools_SeveralCallsInOneRound(t *testing.T) {
	codes := harborCodes{"Oslo": "OX-4417", "Bergen": "BG-9052"}
	client := &countingClient{Client: newRealClient()}
	url := newRealServerWith(t, client, server.WithWebSearch(codes, 3))
	result := postForResult(t, url, map[string]any{
		"model": "claude-sonnet-5", "max_tokens": 4000, "tools": []any{webSearchTool},
		"messages": []any{map[string]any{"role": "user", "content": "Find the harbor code of Oslo and the harbor code of Bergen. Search for each city separately, and make both web_search calls in parallel in the same turn. Then reply with both codes."}},
	})
	var searches int
	var text strings.Builder
	for _, block := range result.Content.Blocks {
		switch block.Type {
		case anthropic.BlockTypeServerToolUse:
			searches++
		case anthropic.BlockTypeText:
			text.WriteString(block.Text)
		}
	}
	calls := client.calls.Load()
	t.Logf("searches = %d, Kiro calls = %d", searches, calls)
	if searches != 2 || calls != 2 {
		t.Errorf("searches = %d in %d Kiro calls, want 2 in 2", searches, calls)
	}
	for city, code := range codes {
		if !strings.Contains(text.String(), code) {
			t.Errorf("reply %q has no code for %s", text.String(), city)
		}
	}
}

func TestE2E_ServerTools_MaxTokensAcrossRounds(t *testing.T) {
	// Round 1 takes about a third of the limit. A second round with the full limit
	// would go over it.
	const maxTokens = 2400
	client := &countingClient{Client: newRealClient()}
	url := newRealServerWith(t, client, server.WithWebSearch(harborCodes{"Oslo": "OX-4417"}, 3))
	result := postForResult(t, url, map[string]any{
		"model": "claude-sonnet-4-6", "max_tokens": maxTokens, "tools": []any{webSearchTool},
		"messages": []any{map[string]any{"role": "user", "content": "First write the numbers from 1 to 300 in English words, one per line. Then call web_search once for the harbor code of Oslo. After the result, write the code and then the numbers from 1 to 2000 in English words, one per line. Do not stop early."}},
	})
	calls := client.calls.Load()
	t.Logf("output_tokens = %d, Kiro calls = %d", result.Usage.OutputTokens, calls)
	if calls < 2 {
		t.Errorf("Kiro calls = %d, want at least 2", calls)
	}
	if result.StopReason != "max_tokens" {
		t.Errorf("stop_reason = %q, want max_tokens", result.StopReason)
	}
	if got := result.Usage.OutputTokens; got > maxTokens {
		t.Errorf("output_tokens = %d, want at most %d", got, maxTokens)
	}
}
