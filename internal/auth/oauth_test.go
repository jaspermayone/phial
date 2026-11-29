package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// The first introspection call drops its connection, as a proxy does with a
// pooled connection it already closed. The second call must answer.
func TestIntrospectRetriesADroppedConnection(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Fatal(err)
			}
			conn.Close()
			return
		}
		if err := r.ParseForm(); err != nil || r.PostForm.Get("token") != "tok" {
			t.Errorf("second call lost the form: %v %q", err, r.PostForm.Get("token"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"active":true,"sub":"jsp"}`))
	}))
	defer srv.Close()

	o := &OAuth{IntrospectionURL: srv.URL, ClientID: "lard", ClientSecret: "s", HTTP: srv.Client()}
	res, ok := o.introspect(context.Background(), "tok")
	if !ok || !res.Active {
		t.Fatalf("introspect = %+v, %v; want an active result", res, ok)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("calls = %d, want 2", n)
	}
}

// A server that drops every connection gives up after two tries.
func TestIntrospectGivesUpAfterTwoTries(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		conn, _, _ := w.(http.Hijacker).Hijack()
		conn.Close()
	}))
	defer srv.Close()

	o := &OAuth{IntrospectionURL: srv.URL, HTTP: srv.Client()}
	if _, ok := o.introspect(context.Background(), "tok"); ok {
		t.Fatal("introspect succeeded against a server that drops every connection")
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("calls = %d, want 2", n)
	}
}

func TestAuthServerMetadataURL(t *testing.T) {
	for _, c := range []struct{ issuer, want string }{
		{"https://a.hogwarts.dev/application/o/lard/", "https://a.hogwarts.dev/.well-known/oauth-authorization-server/application/o/lard/"},
		{"https://a.example/tenant", "https://a.example/.well-known/oauth-authorization-server/tenant"},
		{"https://a.example/", "https://a.example/.well-known/oauth-authorization-server"},
		{"https://a.example", "https://a.example/.well-known/oauth-authorization-server"},
		{"https://a.example:8443/a%2Fb/", "https://a.example:8443/.well-known/oauth-authorization-server/a%2Fb/"},
	} {
		if got := authServerMetadataURL(c.issuer); got != c.want {
			t.Errorf("authServerMetadataURL(%q) = %q, want %q", c.issuer, got, c.want)
		}
	}
}

// TestAuthServerMetadataRedirectsWhereDiscoveryFoundIt pins the redirect to
// the location the document was really read from. Authentik serves its
// metadata only under the issuer's own path and answers 404 at the RFC 8414
// path, so a URL derived from the issuer sent every client to a 404.
func TestAuthServerMetadataRedirectsWhereDiscoveryFoundIt(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
		if r.URL.Path == "/application/o/lard/.well-known/openid-configuration" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"issuer":"` + "http://" + r.Host + `/application/o/lard/","token_endpoint":"http://` + r.Host + `/application/o/token/"}`))
			return
		}
		http.NotFound(w, r) // every other candidate, as Authentik does
	}))
	defer srv.Close()

	o := &OAuth{Issuer: srv.URL + "/application/o/lard", HTTP: srv.Client()}
	w := httptest.NewRecorder()
	o.AuthServerMetadata(w, httptest.NewRequest("GET", PathAuthServer, nil))
	want := srv.URL + "/application/o/lard/.well-known/openid-configuration"
	if w.Code != http.StatusFound || w.Header().Get("Location") != want {
		t.Fatalf("redirect = %d %q, want 302 %q", w.Code, w.Header().Get("Location"), want)
	}
	if len(asked) == 0 {
		t.Fatal("discovery made no request")
	}
}

// TestAuthServerMetadataFallsBackWhenDiscoveryFails keeps the old derived
// URL as the answer when the provider cannot be reached, so an outage does
// not turn this endpoint into a 404.
func TestAuthServerMetadataFallsBackWhenDiscoveryFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	defer srv.Close()

	o := &OAuth{Issuer: srv.URL + "/application/o/lard", HTTP: srv.Client()}
	w := httptest.NewRecorder()
	o.AuthServerMetadata(w, httptest.NewRequest("GET", PathAuthServer, nil))
	want := authServerMetadataURL(o.Issuer)
	if w.Code != http.StatusFound || w.Header().Get("Location") != want {
		t.Fatalf("redirect = %d %q, want 302 %q", w.Code, w.Header().Get("Location"), want)
	}
}

// TestProtectedResourceNamesTheProxyWhenItIsOn checks the one field that
// decides which authorization server a client discovers. With the proxy on
// it has to be phial, because only phial's own metadata carries a
// registration endpoint; the upstream's does not.
func TestProtectedResourceNamesTheProxyWhenItIsOn(t *testing.T) {
	read := func(o *OAuth) []string {
		w := httptest.NewRecorder()
		o.ProtectedResourceMetadata(w, httptest.NewRequest("GET", PathProtectedResource+"/mcp", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d", w.Code)
		}
		var doc struct {
			Resource string   `json:"resource"`
			Servers  []string `json:"authorization_servers"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		if doc.Resource != "https://phial.example/mcp" {
			t.Errorf("resource = %q", doc.Resource)
		}
		return doc.Servers
	}

	off := &OAuth{Issuer: "https://a.example/application/o/lard", PublicURL: "https://phial.example"}
	if got := read(off); len(got) != 1 || got[0] != "https://a.example/application/o/lard" {
		t.Errorf("with the proxy off, authorization_servers = %v, want the upstream", got)
	}

	on := &OAuth{Issuer: "https://a.example/application/o/lard", PublicURL: "https://phial.example", ProxyIssuer: "https://phial.example/"}
	if got := read(on); len(got) != 1 || got[0] != "https://phial.example" {
		t.Errorf("with the proxy on, authorization_servers = %v, want phial itself", got)
	}
}

func TestAuthServerMetadataWithoutIssuer(t *testing.T) {
	w := httptest.NewRecorder()
	(&OAuth{}).AuthServerMetadata(w, httptest.NewRequest("GET", PathAuthServer, nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 rather than a redirect to itself", w.Code)
	}
}
