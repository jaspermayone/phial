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
	m      *tenant.Manager
	v      *tenant.View
	cookie *http.Cookie
	csrf   string
	prID   string
}

// newFixture makes a store with one pending proposal. An empty
// proposalText uses a short default.
func newFixture(t *testing.T, proposalText string) *fixture {
	t.Helper()
	if proposalText == "" {
		proposalText = "The JS engine lives in crates/crane-js, with tests in tests/js"
	}
	m, err := tenant.New(t.TempDir(), rank.Default(), []tenant.Pool{
		{Name: "crane", Members: []string{"jsp"}, Subjects: []string{"areas/crane"}},
		{Name: "ro", Members: []string{"ana"}, Readers: []string{"jsp"}, Subjects: []string{"areas/ro"}},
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
	return &fixture{ui: ui, a: a, m: m, v: v, cookie: cookie, csrf: a.SessionFrom(r).CSRF, prID: pr.ID}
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

// TestProposalPageShowsAllOfALongText checks that a long text is not
// hidden, since Apply writes all of it, and that it cannot push the buttons
// down.
func TestProposalPageShowsAllOfALongText(t *testing.T) {
	long := "The JS engine lives in crates/crane-js. " + strings.Repeat("filler ", 270) + "TAIL"
	f := newFixture(t, long)
	r := httptest.NewRequest("GET", "/proposals/"+f.prID, nil)
	r.AddCookie(f.cookie)
	w := httptest.NewRecorder()
	f.ui.ServeHTTP(w, r)
	body := w.Body.String()
	if !strings.Contains(body, "filler TAIL") || !strings.Contains(body, `class="scrollbox"`) {
		t.Fatal("the page does not show all of the long text in a box")
	}
	if strings.Index(body, "/apply") > strings.Index(body, "filler") {
		t.Fatal("the apply button comes after the long text")
	}
}

func TestProposalPageShowsKindAndPathChanges(t *testing.T) {
	f := newFixture(t, "")
	ctx := context.Background()
	_, pr, err := f.v.Proposal(ctx, f.prID)
	if err != nil {
		t.Fatal(err)
	}
	np, err := f.v.Propose(ctx, store.Proposal{TargetID: pr.TargetID, Text: "The JS engine moved", Kind: "decision", Paths: []string{"build.js"}, ProposedBy: "jsp", Source: store.SourceMCP})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/proposals/"+np.ID, nil)
	r.AddCookie(f.cookie)
	w := httptest.NewRecorder()
	f.ui.ServeHTTP(w, r)
	body := w.Body.String()
	for _, want := range []string{"Kind: <del>fact</del> <ins>decision</ins>", "Paths: <del>(none)</del> <ins>build.js</ins>"} {
		if !strings.Contains(body, want) {
			t.Errorf("page missing %q", want)
		}
	}
}

func TestResolveRefusesReadOnlyAndResolved(t *testing.T) {
	f := newFixture(t, "")
	ok := func(r *http.Request) { r.AddCookie(f.cookie) }
	form := url.Values{"csrf": {f.csrf}}

	if w := f.post("/proposals/"+f.prID+"/apply", form, ok); w.Code != http.StatusSeeOther {
		t.Fatalf("first apply: status %d", w.Code)
	}
	if w := f.post("/proposals/"+f.prID+"/apply", form, ok); w.Code != http.StatusBadRequest {
		t.Errorf("second apply: status %d", w.Code)
	}
	if w := f.post("/proposals/"+f.prID+"/reject", form, ok); w.Code != http.StatusBadRequest {
		t.Errorf("reject after apply: status %d", w.Code)
	}
	if got := f.state(t); got != "applied" {
		t.Errorf("state = %s", got)
	}

	// jsp only reads the pool "ro".
	ctx := context.Background()
	ro, err := f.m.PoolStore("ro")
	if err != nil {
		t.Fatal(err)
	}
	p, _, err := ro.Remember(ctx, store.RememberInput{Subject: "areas/ro", Text: "Read-only fact", Actor: "ana"})
	if err != nil {
		t.Fatal(err)
	}
	pr, err := ro.Propose(ctx, store.Proposal{TargetID: p.ID, Text: "Read-only fact, changed", ProposedBy: "extract"})
	if err != nil {
		t.Fatal(err)
	}
	if w := f.post("/proposals/"+pr.ID+"/apply", form, ok); w.Code != http.StatusBadRequest {
		t.Errorf("apply in a read-only pool: status %d", w.Code)
	}
	if got := must(ro.GetProposal(ctx, pr.ID)); got.State != "pending" {
		t.Errorf("read-only proposal state = %s", got.State)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
