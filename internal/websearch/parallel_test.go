package websearch

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/d-kuro/kirocc/internal/anthropic"
)

func parallelFixture(t *testing.T, timeout time.Duration, answer http.HandlerFunc) *parallelProvider {
	t.Helper()
	provider, err := New(Config{Provider: "parallel", APIKey: "secret", URL: "https://other.invalid", Timeout: timeout})
	if err != nil {
		t.Fatal(err)
	}
	p := provider.(*parallelProvider)
	if p.Name() != "parallel" || p.endpoint != "https://mcp.parallel.ai/mcp?tools=web_search" ||
		p.client.Jar != nil || p.client.Transport.(*http.Transport).Proxy != nil {
		t.Fatal("expected fixed anonymous endpoint and direct transport")
	}
	var count atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		step := count.Add(1)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		if r.Method != http.MethodPost || r.URL.RequestURI() != "/mcp?tools=web_search" ||
			strings.Contains(string(body), "secret") || strings.Contains(fmt.Sprint(r.Header), "secret") {
			t.Error("unexpected request or leaked settings")
		}
		var msg struct {
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.Unmarshal(body, &msg); err != nil {
			t.Error(err)
			return
		}
		for _, key := range []string{"Authorization", "Proxy-Authorization", "Cookie", "X-Api-Key", "X-Subscription-Token"} {
			if r.Header.Get(key) != "" {
				t.Errorf("unexpected header %s", key)
			}
		}
		if step > 1 && (r.Header.Get("Mcp-Session-Id") != "fixture" || r.Header.Get("MCP-Protocol-Version") != "2025-06-18") {
			t.Error("missing MCP session or negotiated version")
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case step == 1 && msg.Method == "initialize":
			w.Header().Set("Set-Cookie", "id=secret; Path=/")
			w.Header().Set("Mcp-Session-Id", "fixture")
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18","capabilities":{"tools":{}}}}`)
		case step == 2 && msg.Method == "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case step == 3 && msg.Method == "tools/call":
			args, _ := msg.Params["arguments"].(map[string]any)
			queries, _ := args["search_queries"].([]any)
			if len(msg.Params) != 2 || msg.Params["name"] != "web_search" || len(args) != 2 ||
				args["objective"] != "月食 forecast" || len(queries) != 1 || queries[0] != "月食 forecast" {
				t.Error("expected only the original query")
			}
			answer(w, r)
		default:
			t.Errorf("unexpected MCP request %d: %s", step, msg.Method)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(p.client.CloseIdleConnections)
	p.endpoint = server.URL + "/mcp?tools=web_search"
	return p
}

func TestParallelSearch(t *testing.T) {
	p := parallelFixture(t, 0, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":2,"result":{"structuredContent":{"results":[
			{"url":"https://secret.invalid/"},
			{"url":"https://@example.org/"},
			{"url":"https://a.example.org/a?q=1#part","title":"One","excerpts":["雪","forecast"]},
			{"url":"https://example.org/b","title":"Two","snippet":"clouds"},
			{"url":"https://example.org/c"}
		]}}}`)
	})
	def := webSearchTool()
	def.BlockedDomains = []string{"secret.invalid"}
	c := NewContext([]anthropic.Tool{def}, p, 2)
	got, err := c.Search(t.Context(), " 月食 forecast ")
	if err != nil || len(got) != 2 || got[0].URL != "https://a.example.org/a?q=1#part" ||
		got[0].Snippet != "雪 forecast" || got[1].URL != "https://example.org/b" {
		t.Fatalf("search = %+v, %v", got, err)
	}
}

func TestParallelSSE(t *testing.T) {
	p := parallelFixture(t, time.Second, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		_, _ = io.WriteString(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\n")
		_, _ = io.WriteString(w, ": ping\r\n\r\nevent: message\r\ndata: {\"jsonrpc\":\"2.0\",\"id\":2,\r\n")
		_, _ = io.WriteString(w, `data: "result":{"content":[{"type":"text","text":"Title: One\nURL: https://example.org/\nExcerpts:\n雪\nURL: https://other.invalid/"}]}}`+"\r\n\r\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	got, err := p.Search(t.Context(), Query{Text: "月食 forecast", AllowedDomains: []string{"example.org", "other.invalid"}})
	if err != nil || len(got) != 1 || got[0].Title != "One" || got[0].URL != "https://example.org/" || !strings.HasPrefix(got[0].Snippet, "雪") {
		t.Fatalf("SSE = %+v, %v", got, err)
	}
}

func TestParallelEncodedResults(t *testing.T) {
	p := parallelFixture(t, 0, func(w http.ResponseWriter, _ *http.Request) {
		text := `{"results":[{"url":"https://other.example/"},{"url":"https://example.org/","snippet":"` + strings.Repeat("雪", 900) + `"}]}`
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":2,"result":{"content":[{"type":"text","text":%q}]}}`, text)
	})
	got, err := p.Search(t.Context(), Query{Text: "月食 forecast", AllowedDomains: []string{"example.org"}, MaxResults: 1})
	if err != nil || len(got) != 1 || got[0].URL != "https://example.org/" || got[0].Snippet != strings.Repeat("雪", maxSnippetLen)+"…" {
		t.Fatalf("encoded results = %+v, %v", got, err)
	}
}

func TestParallelErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"empty", 200, `{"jsonrpc":"2.0","id":2,"result":{"structuredContent":{"results":[]}}}`, nil},
		{"missing", 200, `{"jsonrpc":"2.0","id":2,"result":{}}`, ErrUnavailable},
		{"tool error", 200, `{"jsonrpc":"2.0","id":2,"result":{"isError":true,"content":[{"type":"text","text":"secret"}]}}`, ErrUnavailable},
		{"mismatch", 200, `{"jsonrpc":"2.0","id":9,"result":{"structuredContent":{"results":[]}}}`, ErrUnavailable},
		{"rpc error", 200, `{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"secret"}}`, ErrUnavailable},
		{"invalid source", 200, `{"jsonrpc":"2.0","id":2,"result":{"structuredContent":{"results":[{"url":"https://@example.org"}]}}}`, ErrUnavailable},
		{"redirect", 307, "secret", ErrUnavailable},
		{"quota", 429, "secret", ErrTooManyRequests},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := parallelFixture(t, 0, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", "/unexpected")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			got, err := p.Search(t.Context(), Query{Text: "月食 forecast"})
			if len(got) != 0 || !errors.Is(err, tc.want) || strings.Contains(fmt.Sprint(err), "secret") {
				t.Fatalf("results = %+v, err = %v", got, err)
			}
		})
	}
}

func TestParallelCancellation(t *testing.T) {
	for _, cancelEarly := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		p := parallelFixture(t, 200*time.Millisecond, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			if cancelEarly {
				cancel()
			}
			for {
				_, _ = io.WriteString(w, ": ping\n\n")
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
					return
				case <-time.After(10 * time.Millisecond):
				}
			}
		})
		_, err := p.Search(ctx, Query{Text: "月食 forecast"})
		cancel()
		want := context.DeadlineExceeded
		if cancelEarly {
			want = context.Canceled
		}
		if !errors.Is(err, want) || !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v, want %v and unavailable", err, want)
		}
	}
}

func TestParallelResponseLimit(t *testing.T) {
	for _, kind := range []string{"application/json", "text/event-stream"} {
		r := strings.NewReader(strings.Repeat("x", maxBodyBytes*2))
		if err := readParallel(r, kind, 2, new(parallelReply)); !errors.Is(err, ErrUnavailable) || r.Len() < maxBodyBytes-1 {
			t.Fatalf("%s: err = %v, %d unread", kind, err, r.Len())
		}
	}
}

func TestParallelSourceURL(t *testing.T) {
	for _, host := range []string{"", "@example.org", "user:pass@example.org", "example.org:",
		"example.org:0", "example.org:65536", "example.org:bad", ".example.org", "bad..org",
		"-bad.org", "bad_.org", "bad-.org", "bad host", "bad.org\\@example.org",
		"[::1]suffix", "[example.org]", "[1.2.3.4]", "example.org/?bad=%zz", "999.0.0.1", "exa%6dple.org"} {
		if validParallelURL("https://" + host + "/") {
			t.Errorf("accepted authority %q", host)
		}
	}
}
