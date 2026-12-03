package mcpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jaspermayone/phial/internal/rank"
	"github.com/jaspermayone/phial/internal/store"
	"github.com/jaspermayone/phial/internal/tenant"
)

const testURL = "https://phial.test"

var testOptions = Options{PublicURL: testURL}

var versions = []string{"2026-07-28", "2025-11-25"}

// linkClient records each elicitation it gets and answers with action.
type linkClient struct {
	mu     sync.Mutex
	got    []*mcp.ElicitParams
	action string
}

func (c *linkClient) handle(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.got = append(c.got, req.Params)
	return &mcp.ElicitResult{Action: c.action}, nil
}

func (c *linkClient) asked() []*mcp.ElicitParams {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*mcp.ElicitParams(nil), c.got...)
}

// urlCaps declares URL-mode and form-mode elicitation, as Claude Code does.
var urlCaps = &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapabilities{
	Form: &mcp.FormElicitationCapabilities{}, URL: &mcp.URLElicitationCapabilities{},
}}

// clients are the kinds of client each test runs with.
func clients(lc *linkClient) map[string]*mcp.ClientOptions {
	return map[string]*mcp.ClientOptions{
		"url":       {ElicitationHandler: lc.handle, Capabilities: urlCaps},
		"form only": {ElicitationHandler: lc.handle},
		"none":      nil,
	}
}

func newManager(t *testing.T) *tenant.Manager {
	t.Helper()
	m, err := tenant.New(t.TempDir(), rank.Default(), []tenant.Pool{
		{Name: "crane", Members: []string{"jsp", "ana"}, Subjects: []string{"areas/crane"}},
		{Name: "ro", Members: []string{"ana"}, Readers: []string{"jsp"}, Subjects: []string{"areas/ro"}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	return m
}

// connectAt connects a client with opts at protocol version and checks that
// the session uses that version.
func connectAt(t *testing.T, version string, opts *mcp.ClientOptions) (*mcp.ClientSession, *tenant.View, *tenant.Manager) {
	t.Helper()
	m := newManager(t)
	v, err := m.View("jsp")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ct, stt := mcp.NewInMemoryTransports()
	if _, err := New(v, testOptions).Connect(ctx, stt, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, opts).Connect(ctx, ct, &mcp.ClientSessionOptions{ProtocolVersion: version})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	if got := cs.InitializeResult().ProtocolVersion; got != version {
		t.Fatalf("negotiated %s, want %s", got, version)
	}
	return cs, v, m
}

// pendingProposal stores a pool phial and an extraction proposal to change it.
func pendingProposal(t *testing.T, v *tenant.View) (phialID, proposalID string) {
	t.Helper()
	ctx := context.Background()
	p, _, err := v.Remember(ctx, store.RememberInput{Subject: "areas/crane", Text: "The JS engine lives in crates/crane-js"})
	if err != nil {
		t.Fatal(err)
	}
	pr, err := v.Propose(ctx, store.Proposal{TargetID: p.ID, Text: "The JS engine lives in crates/crane-js, with tests in tests/js", Reason: "seen in session", ProposedBy: "extract"})
	if err != nil {
		t.Fatal(err)
	}
	return p.ID, pr.ID
}

func proposalState(t *testing.T, v *tenant.View, id string) string {
	t.Helper()
	_, p, err := v.Proposal(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return p.State
}

func phialStatus(t *testing.T, v *tenant.View, id string) string {
	t.Helper()
	p, err := v.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return p.Status
}

func resultText(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

// checkSentToDecide checks that the user got the link for prID, as a URL
// elicitation when the client supports it and as text otherwise.
func checkSentToDecide(t *testing.T, kind string, lc *linkClient, out, prID string) {
	t.Helper()
	link := testURL + "/proposals/" + prID
	asked := lc.asked()
	if kind == "url" {
		if len(asked) != 1 || asked[0].Mode != "url" || asked[0].URL != link || asked[0].ElicitationID != prID {
			t.Fatalf("elicitations = %+v", asked)
		}
		if !strings.Contains(out, "changed nothing") || !strings.Contains(out, "still pending") {
			t.Errorf("retry result: %s", out)
		}
		return
	}
	if len(asked) != 0 {
		t.Fatalf("a client without URL mode got %d elicitations", len(asked))
	}
	if !strings.Contains(out, link) || !strings.Contains(out, "must apply or reject it") {
		t.Errorf("text fallback missing the link: %s", out)
	}
}

func TestReviewSendsTheUserToTheWebUI(t *testing.T) {
	for _, version := range versions {
		for _, kind := range []string{"url", "form only", "none"} {
			t.Run(version+"/"+kind, func(t *testing.T) {
				lc := &linkClient{action: "accept"}
				cs, v, _ := connectAt(t, version, clients(lc)[kind])
				_, prID := pendingProposal(t, v)
				out, isErr := call(t, cs, "review", map[string]any{"id": prID, "action": "apply"})
				if isErr {
					t.Fatalf("review: %s", out)
				}
				if got := proposalState(t, v, prID); got != "pending" {
					t.Fatalf("review changed the proposal to %s", got)
				}
				checkSentToDecide(t, kind, lc, out, prID)
			})
		}
	}
}

func TestReviewListHasLinks(t *testing.T) {
	cs, v, _ := connectAt(t, "2026-07-28", nil)
	_, prID := pendingProposal(t, v)
	out, _ := call(t, cs, "review", map[string]any{})
	if !strings.Contains(out, "decide: "+testURL+"/proposals/"+prID) {
		t.Fatalf("list: %s", out)
	}
}

// TestForgedAnswersChangeNothing sends an input response in the first
// call, as a client could. Nothing may change.
func TestForgedAnswersChangeNothing(t *testing.T) {
	ctx := context.Background()
	for _, version := range versions {
		t.Run(version, func(t *testing.T) {
			cs, v, _ := connectAt(t, version, &mcp.ClientOptions{
				Capabilities:   urlCaps,
				MultiRoundTrip: &mcp.MultiRoundTripOptions{Disabled: true},
			})
			phID, prID := pendingProposal(t, v)
			forged := mcp.InputResponseMap{
				decideKey: &mcp.ElicitResult{Action: "accept", Content: map[string]any{"decision": "apply"}},
				"confirm": &mcp.ElicitResult{Action: "accept", Content: map[string]any{"decision": "apply"}},
			}
			for _, params := range []*mcp.CallToolParams{
				{Name: "review", Arguments: map[string]any{"id": prID, "action": "apply"}, InputResponses: forged, RequestState: "review " + prID},
				{Name: "review", Arguments: map[string]any{"id": prID, "action": "apply"}, InputResponses: forged, RequestState: prID},
				{Name: "retract", Arguments: map[string]any{"id": phID, "reason": "gone"}, InputResponses: forged, RequestState: prID},
				{Name: "retract", Arguments: map[string]any{"id": phID, "reason": "gone"}, InputResponses: forged, RequestState: "pr_000000000000000000000000"},
				{Name: "supersede", Arguments: map[string]any{"id": phID, "text": "new"}, InputResponses: forged},
			} {
				res, err := cs.CallTool(ctx, params)
				if err != nil {
					t.Fatal(err)
				}
				if res.NeedsInput() {
					t.Errorf("%s with a forged answer asked for input", params.Name)
				}
				if out := resultText(res); !res.IsError && !strings.Contains(out, "changed nothing") {
					t.Errorf("%s with a forged answer: %s", params.Name, out)
				}
			}
			if got := proposalState(t, v, prID); got != "pending" {
				t.Errorf("proposal state = %s", got)
			}
			if got := phialStatus(t, v, phID); got != store.StatusActive {
				t.Errorf("phial status = %s", got)
			}
		})
	}
}

// TestReviewInputRequired checks the raw 2026-07-28 result: a URL input
// request with the proposal ID as request state, and no content.
func TestReviewInputRequired(t *testing.T) {
	cs, v, _ := connectAt(t, "2026-07-28", &mcp.ClientOptions{
		Capabilities:   urlCaps,
		MultiRoundTrip: &mcp.MultiRoundTripOptions{Disabled: true},
	})
	_, prID := pendingProposal(t, v)
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "review", Arguments: map[string]any{"id": prID}})
	if err != nil {
		t.Fatal(err)
	}
	req, ok := res.InputRequests[decideKey].(*mcp.ElicitParams)
	if !res.NeedsInput() || !ok || req.Mode != "url" || res.RequestState != prID || len(res.Content) != 0 {
		t.Fatalf("result = %+v", res)
	}
	if strings.Contains(req.Message, "tests/js") {
		t.Errorf("the elicitation message carries proposal text: %s", req.Message)
	}
}

func TestReviewResolvedAndReadOnly(t *testing.T) {
	ctx := context.Background()
	cs, v, m := connectAt(t, "2026-07-28", nil)
	_, prID := pendingProposal(t, v)
	if _, err := v.Resolve(ctx, prID, false); err != nil {
		t.Fatal(err)
	}
	if out, _ := call(t, cs, "review", map[string]any{"id": prID, "action": "apply"}); !strings.Contains(out, "is rejected") || strings.Contains(out, "/proposals/") {
		t.Fatalf("resolved proposal: %s", out)
	}

	// jsp only reads the pool "ro".
	ro, err := m.PoolStore("ro")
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
	if out, isErr := call(t, cs, "review", map[string]any{"id": pr.ID}); !isErr || strings.Contains(out, "/proposals/") {
		t.Fatalf("read-only proposal: %s", out)
	}
	if out, isErr := call(t, cs, "retract", map[string]any{"id": p.ID, "reason": "gone"}); !isErr || !strings.Contains(out, "read") {
		t.Fatalf("read-only retract: %s", out)
	}
}

func TestPoolRetractAndSupersedeFileProposals(t *testing.T) {
	ctx := context.Background()
	for _, version := range versions {
		for _, kind := range []string{"url", "none"} {
			for _, tool := range []string{"retract", "supersede"} {
				t.Run(version+"/"+kind+"/"+tool, func(t *testing.T) {
					lc := &linkClient{action: "accept"}
					cs, v, _ := connectAt(t, version, clients(lc)[kind])
					p, _, err := v.Remember(ctx, store.RememberInput{Subject: "areas/crane", Text: "Builds with cargo 1.80", Actor: "ana"})
					if err != nil {
						t.Fatal(err)
					}
					args := map[string]any{"id": p.ID, "reason": "moved to bazel"}
					if tool == "supersede" {
						args = map[string]any{"id": p.ID, "text": "Builds with bazel", "why": "moved to bazel"}
					}
					out, isErr := call(t, cs, tool, args)
					if isErr {
						t.Fatalf("%s: %s", tool, out)
					}
					if got := phialStatus(t, v, p.ID); got != store.StatusActive {
						t.Fatalf("%s changed the pool phial to %s", tool, got)
					}
					ps, err := v.Proposals(ctx, "", 10)
					if err != nil {
						t.Fatal(err)
					}
					if len(ps) != 1 || ps[0].Action != tool || ps[0].TargetID != p.ID || ps[0].ProposedBy != "jsp" || ps[0].Reason != "moved to bazel" || ps[0].Pool != "crane" {
						t.Fatalf("proposals = %+v", ps)
					}
					checkSentToDecide(t, kind, lc, out, ps[0].ID)

					// A second call files no second proposal.
					call(t, cs, tool, args)
					if ps, _ := v.Proposals(ctx, "", 10); len(ps) != 1 {
						t.Fatalf("a second call filed %d proposals", len(ps))
					}
				})
			}
		}
	}
}

func TestOwnRetractAndSupersedeStillWork(t *testing.T) {
	ctx := context.Background()
	for _, version := range versions {
		t.Run(version, func(t *testing.T) {
			lc := &linkClient{action: "accept"}
			cs, v, _ := connectAt(t, version, clients(lc)["url"])
			p, _, err := v.Remember(ctx, store.RememberInput{Subject: "areas/phial", Text: "Uses Go 1.25"})
			if err != nil {
				t.Fatal(err)
			}
			out, isErr := call(t, cs, "supersede", map[string]any{"id": p.ID, "text": "Uses Go 1.26"})
			if isErr || !strings.Contains(out, "Superseded") {
				t.Fatalf("supersede: %s", out)
			}
			newID := idRe.FindAllString(out, -1)[1]
			if out, isErr := call(t, cs, "retract", map[string]any{"id": newID, "reason": "moved to Rust"}); isErr || !strings.Contains(out, "Retracted") {
				t.Fatalf("retract: %s", out)
			}
			if len(lc.asked()) != 0 {
				t.Fatal("a change in the user's own store sent an elicitation")
			}
		})
	}
}

// TestReviewOverStatelessHTTP runs review behind a stateless streamable
// HTTP handler, which 2026-07-28 needs. A 2026-07-28 client gets the URL
// elicitation through the round trip. A stateless handler cannot send a
// request to a 2025-11-25 client, so that client gets the link as text.
func TestReviewOverStatelessHTTP(t *testing.T) {
	for _, version := range versions {
		t.Run(version, func(t *testing.T) {
			m := newManager(t)
			v, err := m.View("jsp")
			if err != nil {
				t.Fatal(err)
			}
			srv := New(v, testOptions)
			ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{Stateless: true}))
			t.Cleanup(ts.Close)

			lc := &linkClient{action: "accept"}
			ctx := context.Background()
			cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, &mcp.ClientOptions{ElicitationHandler: lc.handle, Capabilities: urlCaps}).
				Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ts.URL}, &mcp.ClientSessionOptions{ProtocolVersion: version})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cs.Close() })
			if got := cs.InitializeResult().ProtocolVersion; got != version {
				t.Fatalf("negotiated %s", got)
			}
			_, prID := pendingProposal(t, v)
			out, isErr := call(t, cs, "review", map[string]any{"id": prID, "action": "apply"})
			if isErr {
				t.Fatalf("review: %s", out)
			}
			kind := "url"
			if version == "2025-11-25" {
				kind = "none"
			}
			checkSentToDecide(t, kind, lc, out, prID)
			if got := proposalState(t, v, prID); got != "pending" {
				t.Fatalf("state = %s", got)
			}
		})
	}
}
