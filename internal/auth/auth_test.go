package auth

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

const tok = "0123456789abcdef0123456789abcdef"

func TestBearer(t *testing.T) {
	a := New(tok, false)
	h := a.Bearer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	for hdr, want := range map[string]int{"": 401, "Bearer wrong": 401, "Basic " + tok: 401, "Bearer " + tok: 204} {
		r := httptest.NewRequest("POST", "/mcp", nil)
		if hdr != "" {
			r.Header.Set("Authorization", hdr)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Errorf("Authorization %q: status %d, want %d", hdr, w.Code, want)
		}
		if w.Code == 401 && w.Header().Get("WWW-Authenticate") == "" {
			t.Errorf("401 without WWW-Authenticate")
		}
	}
}

func cookieFrom(w *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if c.Name == CookieName {
			return c
		}
	}
	return nil
}

func TestSessionRoundTripAndExpiry(t *testing.T) {
	now := time.Date(2026, 10, 31, 0, 0, 0, 0, time.UTC)
	a := New(tok, true)
	a.Now = func() time.Time { return now }
	w := httptest.NewRecorder()
	a.StartSession(w, "jsp")
	c := cookieFrom(w)
	// Lax, not Strict: see TestSessionCookieIsLax. Strict broke the OAuth
	// consent page, which is reached from another origin by design.
	if c == nil || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode {
		t.Fatalf("cookie = %+v", c)
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(c)
	if s := a.SessionFrom(r); s == nil || s.Subject != "jsp" {
		t.Fatalf("valid session rejected or wrong subject: %+v", s)
	}

	forged := *c
	forged.Value = strings.Replace(c.Value, c.Value[:3], "999", 1)
	r2 := httptest.NewRequest("GET", "/", nil)
	r2.AddCookie(&forged)
	if a.SessionFrom(r2) != nil {
		t.Fatal("forged session accepted")
	}

	other := New("ffffffffffffffffffffffffffffffff", true)
	if other.SessionFrom(r) != nil {
		t.Fatal("session from another token accepted")
	}

	now = now.Add(SessionTTL + time.Second)
	if a.SessionFrom(r) != nil {
		t.Fatal("expired session accepted")
	}
}

func TestCSRF(t *testing.T) {
	a := New(tok, false)
	w := httptest.NewRecorder()
	a.StartSession(w, "jsp")
	get := httptest.NewRequest("GET", "/", nil)
	get.AddCookie(cookieFrom(w))
	s := a.SessionFrom(get)

	post := func(csrf, origin string) bool {
		r := httptest.NewRequest("POST", "http://phial.test/retract", strings.NewReader(url.Values{"csrf": {csrf}}.Encode()))
		r.Host = "phial.test"
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		return a.CheckCSRF(r, s)
	}
	if !post(s.CSRF, "") || !post(s.CSRF, "http://phial.test") {
		t.Fatal("valid CSRF rejected")
	}
	if post("nope", "") || post(s.CSRF, "https://evil.example") {
		t.Fatal("bad CSRF accepted")
	}
}

func TestDisabled(t *testing.T) {
	a := New("", false)
	if a.Enabled() || !a.CheckToken("anything") || a.SessionFrom(httptest.NewRequest("GET", "/", nil)) == nil {
		t.Fatal("disabled auth should let every request in")
	}
}

func TestSameOriginBehindAProxy(t *testing.T) {
	a := New(tok, true)
	a.Origin = OriginOf("https://phial.hogwarts.dev/")
	r := httptest.NewRequest("POST", "http://127.0.0.1:7480/login", nil)
	r.Host = "127.0.0.1:7480" // the proxy rewrote Host
	r.Header.Set("Origin", "https://phial.hogwarts.dev")
	if !a.SameOrigin(r) {
		t.Fatal("public origin refused behind a Host-rewriting proxy")
	}
	r.Header.Set("Origin", "https://evil.example")
	if a.SameOrigin(r) {
		t.Fatal("foreign origin accepted")
	}
}

// TestSessionCookieIsLax pins the attribute that broke the OAuth consent page
// in production. The page is entered from a third party by design: the client
// sends the browser to /oauth/authorize, which lands on /oauth/consent. Chrome
// withholds a SameSite=Strict cookie for every request in a redirect chain
// that began cross-site, so the consent page never saw the session and bounced
// between itself and /login until the browser gave up with
// ERR_TOO_MANY_REDIRECTS, even with a valid session already set.
//
// Four rounds of review missed it because they read code rather than driving a
// browser from another origin.
func TestSessionCookieIsLax(t *testing.T) {
	a := New("0123456789abcdef0123456789abcdef", true)
	a.Now = time.Now

	for _, c := range []struct {
		name string
		set  func(w http.ResponseWriter)
	}{
		{"StartSession", func(w http.ResponseWriter) { a.StartSession(w, "jsp") }},
		{"EndSession", a.EndSession},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c.set(rec)
			cookies := rec.Result().Cookies()
			if len(cookies) != 1 {
				t.Fatalf("set %d cookies, want 1", len(cookies))
			}
			got := cookies[0]
			if got.Name != CookieName {
				t.Errorf("name = %q, want %q", got.Name, CookieName)
			}
			if got.SameSite != http.SameSiteLaxMode {
				t.Errorf("SameSite = %v, want Lax; Strict breaks a consent page reached from another origin", got.SameSite)
			}
			// The rest of the hardening has to stay.
			if !got.HttpOnly {
				t.Error("HttpOnly is off")
			}
			if !got.Secure {
				t.Error("Secure is off despite secure cookies being enabled")
			}
		})
	}
}
