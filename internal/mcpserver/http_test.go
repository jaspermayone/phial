package mcpserver

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jaspermayone/phial/internal/rank"
	"github.com/jaspermayone/phial/internal/tenant"
)

func view(t testing.TB) *tenant.View {
	t.Helper()
	m, err := tenant.New(t.TempDir(), rank.Default(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	v, err := m.View("jsp")
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// TestHTTPHandlerRebindingGuard checks that the SDK's DNS-rebinding guard
// stays on in stateless mode when auth is off, and is off when auth is on.
func TestHTTPHandlerRebindingGuard(t *testing.T) {
	v := view(t)
	resolve := func(*http.Request) (*tenant.View, error) { return v, nil }
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"raw","version":"0"}}}`
	for _, tc := range []struct {
		authed bool
		want   int
	}{{false, http.StatusForbidden}, {true, http.StatusOK}} {
		srv := httptest.NewServer(HTTPHandler(resolve, tc.authed, Options{}))
		req, _ := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(body))
		req.Host = "rebind.example"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		srv.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("authed=%v, foreign Host: %d, want %d", tc.authed, resp.StatusCode, tc.want)
		}
	}
}

// BenchmarkNew measures the cost of one MCP server. HTTPHandler keeps one
// server per identity because of this cost.
func BenchmarkNew(b *testing.B) {
	v := view(b)
	b.ReportAllocs()
	for b.Loop() {
		New(v, Options{})
	}
}
