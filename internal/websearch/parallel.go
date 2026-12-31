package websearch

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// A search spans three MCP messages. Only the query goes to the tool;
// domain filters stay local, and no key or custom endpoint is inherited.
type parallelProvider struct {
	client   *http.Client
	endpoint string
	timeout  time.Duration
}

func newParallel(timeout time.Duration) *parallelProvider {
	return &parallelProvider{
		endpoint: "https://mcp.parallel.ai/mcp?tools=web_search",
		timeout:  timeout,
		client: &http.Client{
			Transport:     &http.Transport{DisableCompression: true, IdleConnTimeout: time.Minute},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

func (*parallelProvider) Name() string { return ProviderParallel }

func (p *parallelProvider) Search(ctx context.Context, q Query) ([]Result, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	results, err := p.search(ctx, q.Text)
	if ctx.Err() != nil {
		return nil, fmt.Errorf("%w: parallel: %w", ErrUnavailable, ctx.Err())
	}
	if err != nil {
		return nil, err
	}
	results = FilterDomains(results, q.AllowedDomains, q.BlockedDomains)
	if q.MaxResults <= 0 {
		q.MaxResults = DefaultMaxResults
	}
	return results[:min(len(results), q.MaxResults)], nil
}

func (p *parallelProvider) search(ctx context.Context, query string) ([]Result, error) {
	headers := http.Header{}
	headers.Set("Content-Type", "application/json")
	headers.Set("Accept", "application/json, text/event-stream")
	headers.Set("Accept-Encoding", "identity")
	var init struct {
		Version string `json:"protocolVersion"`
	}
	err := p.post(ctx, headers, "initialize", 1, map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]string{"name": "kirocc", "version": "1"},
	}, &init)
	if err != nil {
		return nil, err
	}
	switch init.Version {
	case "2025-03-26", "2025-06-18", "2025-11-25":
		headers.Set("MCP-Protocol-Version", init.Version)
	default:
		return nil, ErrUnavailable
	}
	if err := p.post(ctx, headers, "notifications/initialized", 0, struct{}{}, nil); err != nil {
		return nil, err
	}
	var reply parallelReply
	err = p.post(ctx, headers, "tools/call", 2, map[string]any{
		"name":      "web_search",
		"arguments": map[string]any{"objective": query, "search_queries": []string{query}},
	}, &reply)
	if err != nil {
		return nil, err
	}
	return reply.results()
}

func (p *parallelProvider) post(ctx context.Context, headers http.Header, method string, id int, params, result any) error {
	msg := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
	if id != 0 {
		msg["id"] = id
	}
	body, err := json.Marshal(msg)
	if err != nil {
		return ErrUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, bytes.NewReader(body))
	if err != nil {
		return ErrUnavailable
	}
	req.Header = headers.Clone()
	req.GetBody = nil
	resp, err := p.client.Do(req)
	if err != nil {
		return ErrUnavailable
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusTooManyRequests {
		return ErrTooManyRequests
	}
	if id == 0 && (resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent) {
		return nil
	}
	if id == 0 || resp.StatusCode != http.StatusOK || resp.ContentLength > maxBodyBytes {
		return ErrUnavailable
	}
	if enc := resp.Header.Get("Content-Encoding"); enc != "" && !strings.EqualFold(enc, "identity") {
		return ErrUnavailable
	}
	if sid := resp.Header.Get("Mcp-Session-Id"); method == "initialize" && sid != "" {
		if len(sid) > 256 || strings.IndexFunc(sid, func(r rune) bool { return r < '!' || r > '~' }) >= 0 {
			return ErrUnavailable
		}
		headers.Set("Mcp-Session-Id", sid)
	}
	kind, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	return readParallel(resp.Body, kind, id, result)
}

// Bound the entire response, including SSE keepalives. Return on the reply
// event without waiting for the server to close a persistent stream.
func readParallel(body io.Reader, kind string, id int, result any) error {
	r := &io.LimitedReader{R: body, N: maxBodyBytes + 1}
	decode := func(data []byte) (bool, error) {
		var msg struct {
			Version string         `json:"jsonrpc"`
			ID      *int           `json:"id"`
			Method  string         `json:"method"`
			Result  jsontext.Value `json:"result"`
			Error   jsontext.Value `json:"error"`
		}
		if r.N == 0 || json.Unmarshal(data, &msg) != nil || msg.Version != "2.0" {
			return false, ErrUnavailable
		}
		if msg.ID == nil && strings.HasPrefix(msg.Method, "notifications/") {
			return false, nil
		}
		if msg.ID == nil || *msg.ID != id || msg.Error != nil || json.Unmarshal(msg.Result, result) != nil {
			return false, ErrUnavailable
		}
		return true, nil
	}
	switch kind {
	case "application/json":
		data, err := io.ReadAll(r)
		if err == nil {
			if ok, err := decode(data); ok || err != nil {
				return err
			}
		}
	case "text/event-stream":
		scanner := bufio.NewScanner(r)
		scanner.Buffer(nil, maxBodyBytes)
		var data bytes.Buffer
		for scanner.Scan() {
			line := scanner.Bytes()
			if len(line) == 0 && data.Len() > 0 {
				ok, err := decode(data.Bytes())
				if ok || err != nil {
					return err
				}
				data.Reset()
			}
			if part, ok := bytes.CutPrefix(line, []byte("data:")); ok && len(bytes.TrimSpace(part)) > 0 {
				data.Write(part)
				data.WriteByte('\n')
			}
		}
	}
	return ErrUnavailable
}

type parallelHit struct {
	Title    string   `json:"title"`
	URL      string   `json:"url"`
	Excerpts []string `json:"excerpts"`
	Snippet  string   `json:"snippet"`
}

type parallelReply struct {
	IsError    bool           `json:"isError"`
	Structured jsontext.Value `json:"structuredContent"`
	Content    []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
}

func (reply parallelReply) results() ([]Result, error) {
	if reply.IsError {
		return nil, ErrUnavailable
	}
	var hits []parallelHit
	parse := func(data []byte) error {
		var obj struct {
			Results []parallelHit `json:"results"`
		}
		if json.Unmarshal(data, &obj) != nil || obj.Results == nil {
			return ErrUnavailable
		}
		hits = append(hits, obj.Results...)
		return nil
	}
	if reply.Structured != nil {
		if err := parse(reply.Structured); err != nil {
			return nil, err
		}
	} else if len(reply.Content) == 0 {
		return nil, ErrUnavailable
	} else {
		for _, block := range reply.Content {
			if block.Type != "text" {
				return nil, ErrUnavailable
			}
			text := strings.TrimSpace(block.Text)
			if strings.HasPrefix(text, "{") {
				if err := parse([]byte(text)); err != nil {
					return nil, err
				}
				continue
			}
			// Only a block header can identify a source. Excerpts can quote URLs.
			var hit parallelHit
			line, rest, _ := strings.Cut(text, "\n")
			if title, ok := strings.CutPrefix(line, "Title:"); ok {
				hit.Title = strings.TrimSpace(title)
				line, rest, _ = strings.Cut(rest, "\n")
			}
			raw, ok := strings.CutPrefix(line, "URL:")
			if !ok {
				return nil, ErrUnavailable
			}
			hit.URL = strings.TrimSpace(raw)
			hit.Snippet = strings.TrimPrefix(rest, "Excerpts:")
			hits = append(hits, hit)
		}
	}
	var out []Result
	for _, hit := range hits {
		if validParallelURL(hit.URL) {
			snippet := firstNonEmpty(strings.Join(hit.Excerpts, " "), hit.Snippet)
			out = appendResult(out, hit.Title, hit.URL, snippet, "")
		}
	}
	if len(hits) != 0 && len(out) == 0 {
		return nil, ErrUnavailable
	}
	return out, nil
}

var parallelHost = regexp.MustCompile(`^(?:[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?\.)+[a-zA-Z](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?\.?$`)

func validParallelURL(raw string) bool {
	if len(raw) > 2048 || strings.ContainsAny(raw, `\<>"`) || strings.IndexFunc(raw, unicode.IsSpace) >= 0 {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || strings.HasSuffix(u.Host, ":") {
		return false
	}
	// Compare the original authority before using the parsed hostname.
	_, rest, _ := strings.Cut(raw, "://")
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		rest = rest[:i]
	}
	if _, err := url.QueryUnescape(u.RawQuery); err != nil || rest != u.Host {
		return false
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 || len(port) > 5 {
			return false
		}
	}
	host := u.Hostname()
	ip, err := netip.ParseAddr(host)
	if strings.HasPrefix(u.Host, "[") != ip.Is6() {
		return false
	}
	if err == nil {
		return ip.Zone() == "" && ip.Unmap().IsGlobalUnicast() && !ip.Unmap().IsPrivate()
	}
	return len(host) <= 253 && parallelHost.MatchString(host)
}
