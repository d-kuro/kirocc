package server

import (
	"bytes"
	"cmp"
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/d-kuro/kirocc/internal/auth"
	"github.com/d-kuro/kirocc/internal/kiroclient"
	"github.com/d-kuro/kirocc/internal/logging"
	"github.com/d-kuro/kirocc/internal/websearch"
)

// The side query Claude Code issues for one WebSearch call: a single user
// message, the server-tool definition, and nothing else.
const webSearchRequest = `{
	"model":"claude-sonnet-4-6",
	"max_tokens":1024,
	"messages":[{"role":"user","content":"Perform a web search for the query: weather in Selters"}],
	"tool_choice":{"type":"tool","name":"web_search"},
	"tools":[{"type":"web_search_20250305","name":"web_search","max_uses":8}]
}`

// stubSearch is a provider that records its queries and returns scripted hits.
type stubSearch struct {
	name    string
	queries []string
	results []websearch.Result
	err     error
}

func (s *stubSearch) Name() string { return cmp.Or(s.name, "stub") }

func (s *stubSearch) Search(_ context.Context, q websearch.Query) ([]websearch.Result, error) {
	s.queries = append(s.queries, q.Text)
	return s.results, s.err
}

func newE2EServerWithWebSearch(t *testing.T, client kiroclient.Client, p websearch.Provider) *httptest.Server {
	t.Helper()
	mgr := &mockAuthManager{
		creds: &auth.Credentials{
			AccessToken: "test-token",
			ProfileARN:  "arn:test",
			Region:      "us-east-1",
		},
	}
	s := New(mgr, "", client, WithCapture(true), WithWebSearch(p, 3))
	return newTCP4TestServer(t, s.Handler())
}

// webSearchCallEvents is an executor round that calls the synthetic web search
// tool with a real query.
func webSearchCallEvents(query string) []any {
	return toolUseEvent("ws-call-1", "web_search", `{"query":"`+query+`"}`)
}

// The full loop: executor calls web_search → the proxy runs the search → the
// executor answers with the results in context. The client sees
// server_tool_use + web_search_tool_result, which is what Claude Code reads.
func TestE2E_WebSearch_NonStreaming(t *testing.T) {
	provider := &stubSearch{results: []websearch.Result{
		{Title: "Selters weather", URL: "https://example.com/w", Snippet: "12 °C", PageAge: "2 hours ago"},
	}}
	client := &multiResponseClient{responses: [][]any{
		webSearchCallEvents("weather in Selters"),
		textEvents("12 °C and sunny. Source: https://example.com/w"),
	}}
	srv := newE2EServerWithWebSearch(t, client, provider)
	defer srv.Close()

	resp := postMessages(t, srv.URL, webSearchRequest)
	defer func() { _ = resp.Body.Close() }()
	requireStatus(t, resp, 200)
	result := decodeResponse(t, resp)

	if client.callCount != 2 {
		t.Fatalf("upstream calls = %d, want 2 (executor, executor with results)", client.callCount)
	}
	if len(provider.queries) != 1 || provider.queries[0] != "weather in Selters" {
		t.Fatalf("provider queries = %v, want the model's query", provider.queries)
	}

	// The client's definition must not reach Kiro as a callable tool; the
	// synthetic one with a query schema takes its place.
	mctx := client.payloads[0].ConversationState.CurrentMessage.UserInputMessage.UserInputMessageContext
	if mctx == nil || len(mctx.Tools) != 1 {
		t.Fatalf("first payload tools = %+v, want exactly the synthetic web_search", mctx)
	}
	spec := mctx.Tools[0].ToolSpecification
	if spec.Name != "web_search" {
		t.Fatalf("tool = %+v, want web_search", spec)
	}
	if props, _ := spec.InputSchema.JSON["properties"].(map[string]any); props["query"] == nil {
		t.Errorf("tool schema = %+v, want a query property", spec.InputSchema.JSON)
	}

	// Block sequence: server_tool_use(web_search) → web_search_tool_result → text.
	content, _ := result["content"].([]any)
	var types []string
	var searchResult map[string]any
	for _, b := range content {
		block := b.(map[string]any)
		types = append(types, block["type"].(string))
		if block["type"] == "web_search_tool_result" {
			searchResult = block
		}
	}
	if !strings.Contains(strings.Join(types, ","), "server_tool_use,web_search_tool_result") {
		t.Fatalf("content types = %v, want server_tool_use followed by web_search_tool_result", types)
	}
	// The content is an array — that is what tells a client the search
	// succeeded, an object means an error.
	hits, ok := searchResult["content"].([]any)
	if !ok || len(hits) != 1 {
		t.Fatalf("result content = %+v, want an array of one hit", searchResult["content"])
	}
	hit := hits[0].(map[string]any)
	if hit["type"] != "web_search_result" || hit["url"] != "https://example.com/w" {
		t.Errorf("hit = %+v, want a web_search_result carrying the URL", hit)
	}
	if hit["title"] != "Selters weather" {
		t.Errorf("hit title = %v, want the page title", hit["title"])
	}

	// The second round has to carry the results, or the executor answers from
	// nothing.
	// The second round must carry the snippet, not just the URL — feeding
	// results back is pointless if the model only sees a list of links.
	hist := historyText(client.payloads[1])
	if !strings.Contains(hist, "https://example.com/w") {
		t.Errorf("second payload history does not carry the result URL:\n%s", hist)
	}
	if !strings.Contains(hist, "12 °C") {
		t.Errorf("second payload history does not carry the result snippet:\n%s", hist)
	}
}

func TestE2E_WebSearch_Streaming(t *testing.T) {
	provider := &stubSearch{results: []websearch.Result{
		{Title: "Selters weather", URL: "https://example.com/w"},
	}}
	client := &multiResponseClient{responses: [][]any{
		webSearchCallEvents("weather in Selters"),
		textEvents("12 °C and sunny."),
	}}
	srv := newE2EServerWithWebSearch(t, client, provider)
	defer srv.Close()

	resp := postMessages(t, srv.URL, strings.Replace(webSearchRequest, `"max_tokens":1024,`, `"max_tokens":1024,"stream":true,`, 1))
	defer func() { _ = resp.Body.Close() }()
	requireStatus(t, resp, 200)
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	sse := string(body)

	for _, want := range []string{
		`"type":"server_tool_use"`,
		`"name":"web_search"`,
		`"type":"web_search_tool_result"`,
		`"type":"web_search_result"`,
		"https://example.com/w",
	} {
		if !strings.Contains(sse, want) {
			t.Errorf("SSE body is missing %s:\n%s", want, sse)
		}
	}
	// A plain tool_use block for web_search is the bug: Claude Code ignores it
	// and reports an empty result list.
	if strings.Contains(sse, `"type":"tool_use"`) {
		t.Errorf("SSE body carries a client tool_use block for the search:\n%s", sse)
	}
	if got := concatTextDeltas(t, sse); got != "12 °C and sunny." {
		t.Errorf("text = %q, want the final answer", got)
	}
}

// A provider failure is reported as an error block, not an HTTP error: the
// executor can then say the search failed instead of inventing an answer.
func TestE2E_WebSearch_ProviderFailure(t *testing.T) {
	provider := &stubSearch{err: websearch.ErrTooManyRequests}
	client := &multiResponseClient{responses: [][]any{
		webSearchCallEvents("weather in Selters"),
		textEvents("The search was rate limited."),
	}}
	srv := newE2EServerWithWebSearch(t, client, provider)
	defer srv.Close()

	resp := postMessages(t, srv.URL, webSearchRequest)
	defer func() { _ = resp.Body.Close() }()
	requireStatus(t, resp, 200)
	result := decodeResponse(t, resp)

	content, _ := result["content"].([]any)
	var inner map[string]any
	for _, b := range content {
		block := b.(map[string]any)
		if block["type"] == "web_search_tool_result" {
			inner, _ = block["content"].(map[string]any)
		}
	}
	if inner == nil {
		t.Fatalf("content = %+v, want a web_search_tool_result with an error object", content)
	}
	if inner["type"] != "web_search_tool_result_error" || inner["error_code"] != "too_many_requests" {
		t.Errorf("error block = %+v, want too_many_requests", inner)
	}
	if got := historyText(client.payloads[1]); !strings.Contains(got, "too_many_requests") {
		t.Errorf("second payload does not carry the failure:\n%s", got)
	}
}

// max_uses is the client's budget and has to hold: the second search in one
// request is refused without calling the provider again.
func TestE2E_WebSearch_MaxUses(t *testing.T) {
	provider := &stubSearch{results: []websearch.Result{{Title: "w", URL: "https://example.com/w"}}}
	client := &multiResponseClient{responses: [][]any{
		webSearchCallEvents("first query"),
		webSearchCallEvents("second query"),
		textEvents("done"),
	}}
	srv := newE2EServerWithWebSearch(t, client, provider)
	defer srv.Close()

	req := strings.Replace(webSearchRequest, `"max_uses":8`, `"max_uses":1`, 1)
	resp := postMessages(t, srv.URL, req)
	defer func() { _ = resp.Body.Close() }()
	requireStatus(t, resp, 200)
	result := decodeResponse(t, resp)

	if len(provider.queries) != 1 {
		t.Errorf("provider called %d times, want 1 (max_uses)", len(provider.queries))
	}
	var codes []string
	content, _ := result["content"].([]any)
	for _, b := range content {
		block := b.(map[string]any)
		if block["type"] != "web_search_tool_result" {
			continue
		}
		if inner, ok := block["content"].(map[string]any); ok {
			codes = append(codes, inner["error_code"].(string))
		}
	}
	if len(codes) != 1 || codes[0] != "max_uses_exceeded" {
		t.Errorf("error codes = %v, want one max_uses_exceeded", codes)
	}
}

// With no provider configured the request is refused. Answering it without the
// search is the trap: the client reports zero results and no error, and the
// upstream call is billed for nothing.
func TestE2E_WebSearch_NoProviderIsRefused(t *testing.T) {
	client := &capturingClient{events: textEvents("should never run")}
	srv := newE2EServer(t, client)
	defer srv.Close()

	resp := postMessages(t, srv.URL, webSearchRequest)
	defer func() { _ = resp.Body.Close() }()
	requireStatus(t, resp, 400)

	body, _ := io.ReadAll(resp.Body)
	msg := string(body)
	if !strings.Contains(msg, "web_search_20250305") || !strings.Contains(msg, "web-search-provider") {
		t.Errorf("error = %s, want it to name the tool and the flag that enables it", msg)
	}
	if client.captured != nil {
		t.Error("the request reached Kiro, want it refused before any upstream call")
	}
}

func TestE2E_WebSearch_SuccessLogging(t *testing.T) {
	const query = "synthetic private forecast"
	for _, tc := range []struct {
		name, provider   string
		stream, logQuery bool
	}{
		{"parallel", websearch.ProviderParallel, false, false},
		{"parallel streaming", websearch.ProviderParallel, true, false},
		{"brave", websearch.ProviderBrave, false, true},
		{"brave streaming", websearch.ProviderBrave, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			old := slog.Default()
			slog.SetDefault(slog.New(logging.NewOTelHandler(&logs, slog.LevelInfo)))
			t.Cleanup(func() { slog.SetDefault(old) })

			p := &stubSearch{name: tc.provider, results: []websearch.Result{{URL: "https://example.org/"}}}
			client := &multiResponseClient{responses: [][]any{webSearchCallEvents(query), textEvents("Done")}}
			func() {
				srv := newE2EServerWithWebSearch(t, client, p)
				defer srv.Close()
				body := webSearchRequest
				if tc.stream {
					body = strings.Replace(body, `"max_tokens":1024,`, `"max_tokens":1024,"stream":true,`, 1)
				}
				resp := postMessages(t, srv.URL, body)
				defer func() { _ = resp.Body.Close() }()
				requireStatus(t, resp, 200)
				if _, err := io.Copy(io.Discard, resp.Body); err != nil {
					t.Fatal(err)
				}
			}()
			if len(p.queries) != 1 || p.queries[0] != query {
				t.Fatalf("provider queries = %v", p.queries)
			}
			if !tc.logQuery && strings.Contains(logs.String(), query) {
				t.Error("Parallel query leaked into INFO logs")
			}
			for line := range strings.SplitSeq(logs.String(), "\n") {
				if strings.Contains(line, `"body":"web search executed"`) {
					if !strings.Contains(line, `"provider":"`+tc.provider+`"`) || !strings.Contains(line, `"results":1`) ||
						strings.Contains(line, `"query":`) != tc.logQuery || strings.Contains(line, query) != tc.logQuery {
						t.Error("unexpected search success attributes")
					}
					return
				}
			}
			t.Fatal("missing web search success log")
		})
	}
}
