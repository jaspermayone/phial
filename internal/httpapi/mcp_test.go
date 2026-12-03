package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jaspermayone/phial/internal/store"
)

// wire records what an MCP client sends: the JSON-RPC method of each POST,
// the MCP-Protocol-Version header of each request, and the status of each
// GET.
type wire struct {
	next     http.RoundTripper
	mu       sync.Mutex
	methods  []string
	versions []string
	gets     []int
}

func (w *wire) RoundTrip(r *http.Request) (*http.Response, error) {
	var method string
	if r.Body != nil {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		r.Body = io.NopCloser(bytes.NewReader(b))
		var msg struct {
			Method string `json:"method"`
		}
		_ = json.Unmarshal(b, &msg)
		method = msg.Method
	}
	resp, err := w.next.RoundTrip(r)
	w.mu.Lock()
	defer w.mu.Unlock()
	if v := r.Header.Get("MCP-Protocol-Version"); v != "" {
		w.versions = append(w.versions, v)
	}
	if method != "" {
		w.methods = append(w.methods, method)
	}
	if r.Method == http.MethodGet && err == nil {
		w.gets = append(w.gets, resp.StatusCode)
	}
	return resp, err
}

func (w *wire) sent(method string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Contains(w.methods, method)
}

// TestMCPProtocolVersions connects go-sdk clients at protocol revisions
// 2026-07-28, 2025-11-25 and 2025-03-26 to the real handler, with auth on and with auth
// off. Each client must reach the tools.
func TestMCPProtocolVersions(t *testing.T) {
	for _, mode := range []string{"token", "none"} {
		for _, version := range []string{"2026-07-28", "2025-11-25", "2025-03-26"} {
			t.Run(mode+"/"+version, func(t *testing.T) {
				srv, m := server(t, mode)
				ctx := context.Background()
				v, _ := m.View("jsp")
				if _, _, err := v.Remember(ctx, store.RememberInput{Subject: "profile", Text: "Name: Jasper"}); err != nil {
					t.Fatal(err)
				}
				var rt http.RoundTripper = http.DefaultTransport
				if mode == "token" {
					rt = bearer{tok}
				}
				w := &wire{next: rt}
				tr := &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp", HTTPClient: &http.Client{Transport: w}, MaxRetries: -1}
				cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, tr, &mcp.ClientSessionOptions{ProtocolVersion: version})
				if err != nil {
					t.Fatal(err)
				}
				defer cs.Close()
				if got := cs.InitializeResult().ProtocolVersion; got != version {
					t.Fatalf("negotiated %s, want %s", got, version)
				}

				if version == "2026-07-28" {
					if w.sent("initialize") || !w.sent("server/discover") {
						t.Fatalf("2026-07-28 handshake sent %v, want server/discover and no initialize", w.methods)
					}
					d, err := cs.Discover(ctx, nil)
					if err != nil {
						t.Fatal(err)
					}
					if !strings.Contains(d.Instructions, "long-term memory") {
						t.Errorf("discover instructions = %q", d.Instructions)
					}
					if d.CacheScope != "private" {
						t.Errorf("discover cacheScope = %q, want private", d.CacheScope)
					}
					if !slices.Contains(d.SupportedVersions, "2025-11-25") {
						t.Errorf("discover supportedVersions = %v, want 2025-11-25 in it", d.SupportedVersions)
					}
				} else if !w.sent("initialize") || w.sent("server/discover") {
					t.Fatalf("%s handshake sent %v, want initialize and no server/discover", version, w.methods)
				}

				tools, err := cs.ListTools(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				if len(tools.Tools) == 0 {
					t.Fatal("no tools listed")
				}
				if version == "2026-07-28" && tools.CacheScope != "private" {
					t.Errorf("tools/list cacheScope = %q, want private", tools.CacheScope)
				}
				res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "recall", Arguments: map[string]any{"query": "jasper"}})
				if err != nil {
					t.Fatal(err)
				}
				if txt := res.Content[0].(*mcp.TextContent).Text; !strings.Contains(txt, "Name: Jasper") {
					t.Fatalf("recall over HTTP: %s", txt)
				}
				res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "remember", Arguments: map[string]any{"subject": "profile", "text": "Writes over " + version}})
				if err != nil {
					t.Fatal(err)
				}
				if res.IsError {
					t.Fatalf("remember over HTTP: %s", res.Content[0].(*mcp.TextContent).Text)
				}

				w.mu.Lock()
				defer w.mu.Unlock()
				for _, v := range w.versions {
					if v != version {
						t.Errorf("a request sent MCP-Protocol-Version %s, want %s", v, version)
					}
				}
				for _, code := range w.gets {
					if code != http.StatusMethodNotAllowed {
						t.Errorf("GET /mcp = %d, want 405: a stateless server has no standalone stream", code)
					}
				}
			})
		}
	}
}

// TestMCPStatelessNoSession checks that a legacy initialize gets no
// Mcp-Session-Id, and that GET and DELETE get 405.
func TestMCPStatelessNoSession(t *testing.T) {
	srv, _ := server(t, "none")
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"raw","version":"0"}}}`
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(b), `"protocolVersion":"2025-11-25"`) {
		t.Fatalf("initialize = %d %s", resp.StatusCode, b)
	}
	if id := resp.Header.Get("Mcp-Session-Id"); id != "" {
		t.Errorf("Mcp-Session-Id = %q, want none", id)
	}
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		req, _ := http.NewRequest(method, srv.URL+"/mcp", nil)
		req.Header.Set("Accept", "text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s /mcp = %d, want 405", method, resp.StatusCode)
		}
	}
}
