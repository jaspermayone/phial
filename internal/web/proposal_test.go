package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/jaspermayone/phial/internal/auth"
	"github.com/jaspermayone/phial/internal/rank"
	"github.com/jaspermayone/phial/internal/store"
	"github.com/jaspermayone/phial/internal/tenant"
)

const testToken = "0123456789abcdef0123456789abcdef"

type fixture struct {
	ui     *UI
	a      *auth.Auth
	v      *tenant.View
	cookie *http.Cookie
	csrf   string
	prID   string
}

func newFixture(t *testing.T, proposalText string) *fixture {
	t.Helper()
	m, err := tenant.New(t.TempDir(), rank.Default(), []tenant.Pool{
		{Name: "crane", Members: []string{"jsp"}, Subjects: []string{"areas/crane"}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	v, err := m.View("jsp")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	p, _, err := v.Remember(ctx, store.RememberInput{Subject: "areas/crane", Text: "The JS engine lives in crates/crane-js"})
	if err != nil {
		t.Fatal(err)
	}
	pr, err := v.Propose(ctx, store.Proposal{TargetID: p.ID, Text: proposalText, Reason: "seen in session", ProposedBy: "extract"})
	if err != nil {
		t.Fatal(err)
	}
	a := auth.New(testToken, false)
	a.Origin = "https://phial.test"
	ui, err := New(Options{Manager: m, Auth: a, Primary: "jsp", UILogin: "token"})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	a.StartSession(rec, "jsp")
	cookie := rec.Result().Cookies()[0]
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(cookie)
	return &fixture{ui: ui, a: a, v: v, cookie: cookie, csrf: a.SessionFrom(r).CSRF, prID: pr.ID}
}

func (f *fixture) state(t *testing.T) string {
	t.Helper()
	_, p, err := f.v.Proposal(context.Background(), f.prID)
	if err != nil {
		t.Fatal(err)
	}
	return p.State
}

func (f *fixture) post(path string, form url.Values, prep func(*http.Request)) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if prep != nil {
		prep(r)
	}
	w := httptest.NewRecorder()
	f.ui.ServeHTTP(w, r)
	return w
}

// TestResolveNeedsABrowserSession checks that the route MCP sends the user
// to accepts only a session cookie with its CSRF token.
func TestResolveNeedsABrowserSession(t *testing.T) {
	f := newFixture(t, "The JS engine lives in crates/crane-js, with tests in tests/js")
	path := "/proposals/" + f.prID + "/apply"
	bearer := func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+testToken) }

	if w := f.post(path, url.Values{"csrf": {f.csrf}}, bearer); w.Code != http.StatusUnauthorized {
		t.Errorf("bearer token: status %d", w.Code)
	}
	if w := f.post(path, url.Values{}, func(r *http.Request) { r.AddCookie(f.cookie) }); w.Code != http.StatusForbidden {
		t.Errorf("session without CSRF: status %d", w.Code)
	}
	if w := f.post(path, url.Values{"csrf": {"wrong"}}, func(r *http.Request) { r.AddCookie(f.cookie); bearer(r) }); w.Code != http.StatusForbidden {
		t.Errorf("session with a wrong CSRF token: status %d", w.Code)
	}
	if w := f.post(path, url.Values{"csrf": {f.csrf}}, func(r *http.Request) {
		r.AddCookie(f.cookie)
		r.Header.Set("Origin", "https://evil.example")
	}); w.Code != http.StatusForbidden {
		t.Errorf("cross-origin POST: status %d", w.Code)
	}
	if got := f.state(t); got != "pending" {
		t.Fatalf("state = %s after refused requests", got)
	}

	r := httptest.NewRequest("GET", "/proposals/"+f.prID, nil)
	bearer(r)
	w := httptest.NewRecorder()
	f.ui.ServeHTTP(w, r)
	if w.Code != http.StatusSeeOther || !strings.HasPrefix(w.Header().Get("Location"), "/login") {
		t.Errorf("page with a bearer token: status %d, location %q", w.Code, w.Header().Get("Location"))
	}

	if w := f.post(path, url.Values{"csrf": {f.csrf}}, func(r *http.Request) {
		r.AddCookie(f.cookie)
		r.Header.Set("Origin", "https://phial.test")
	}); w.Code != http.StatusSeeOther {
		t.Fatalf("session with CSRF: status %d: %s", w.Code, w.Body)
	}
	if got := f.state(t); got != "applied" {
		t.Fatalf("state = %s", got)
	}
}

func TestProposalPage(t *testing.T) {
	f := newFixture(t, "The JS engine lives in crates/crane-js, with tests in tests/js")
	r := httptest.NewRequest("GET", "/proposals/"+f.prID, nil)
	r.AddCookie(f.cookie)
	w := httptest.NewRecorder()
	f.ui.ServeHTTP(w, r)
	body := w.Body.String()
	if w.Code != 200 {
		t.Fatalf("status %d: %s", w.Code, body)
	}
	for _, want := range []string{"supersede", "areas/crane", "shared: crane", "extract", "seen in session", "<ins>", `action="/proposals/` + f.prID + `/apply"`, `action="/proposals/` + f.prID + `/reject"`, f.csrf} {
		if !strings.Contains(body, want) {
			t.Errorf("page missing %q", want)
		}
	}
}

func TestProposalPageClipsLongText(t *testing.T) {
	long := "The JS engine lives in crates/crane-js. " + strings.Repeat("filler ", 2000) + "TAIL"
	f := newFixture(t, long)
	r := httptest.NewRequest("GET", "/proposals/"+f.prID, nil)
	r.AddCookie(f.cookie)
	w := httptest.NewRecorder()
	f.ui.ServeHTTP(w, r)
	body := w.Body.String()
	if strings.Contains(body, "TAIL") || !strings.Contains(body, "more characters") {
		t.Fatal("long proposal text is not clipped")
	}
	if strings.Index(body, "/apply") > strings.Index(body, "filler") {
		t.Fatal("the apply button comes after the long text")
	}
}
