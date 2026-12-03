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

var versions = []string{"2026-07-28", "2025-11-25"}

// formClient records each form it gets and answers with res.
type formClient struct {
	mu       sync.Mutex
	messages []string
	res      *mcp.ElicitResult
}

func (f *formClient) handle(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.messages = append(f.messages, req.Params.Message)
	return f.res, nil
}

func (f *formClient) asked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.messages...)
}

// connectAt connects a client with opts at protocol version and checks that
// the session uses that version.
func connectAt(t *testing.T, version string, opts *mcp.ClientOptions) (*mcp.ClientSession, *tenant.View) {
	t.Helper()
	m, err := tenant.New(t.TempDir(), rank.Default(), []tenant.Pool{
		{Name: "crane", Members: []string{"jsp", "ana"}, Subjects: []string{"areas/crane"}},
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
	ct, stt := mcp.NewInMemoryTransports()
	if _, err := New(v).Connect(ctx, stt, nil); err != nil {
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
	return cs, v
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
	p, err := v.Proposal(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return p.State
}

func TestReviewAsksTheUser(t *testing.T) {
	cases := []struct {
		name      string
		res       *mcp.ElicitResult
		wantState string
		wantOut   []string
	}{
		{"accept apply", &mcp.ElicitResult{Action: "accept", Content: map[string]any{"decision": "apply", "note": "looks right"}}, "applied", []string{"Applied", "Note from the user: looks right"}},
		{"accept reject", &mcp.ElicitResult{Action: "accept", Content: map[string]any{"decision": "reject"}}, "rejected", []string{"The user chose reject, not apply.", "Rejected"}},
		{"accept skip", &mcp.ElicitResult{Action: "accept", Content: map[string]any{"decision": "skip"}}, "pending", []string{"The user chose skip.", "Nothing changed"}},
		{"decline", &mcp.ElicitResult{Action: "decline"}, "pending", []string{"declined", "Nothing changed", "still pending"}},
		{"cancel", &mcp.ElicitResult{Action: "cancel"}, "pending", []string{"cancelled", "Nothing changed", "still pending"}},
	}
	for _, version := range versions {
		for _, tc := range cases {
			t.Run(version+"/"+tc.name, func(t *testing.T) {
				fc := &formClient{res: tc.res}
				cs, v := connectAt(t, version, &mcp.ClientOptions{ElicitationHandler: fc.handle})
				_, prID := pendingProposal(t, v)

				// The agent asks to apply in every case. The user's answer decides.
				out, isErr := call(t, cs, "review", map[string]any{"id": prID, "action": "apply"})
				if isErr {
					t.Fatalf("review: %s", out)
				}
				for _, want := range tc.wantOut {
					if !strings.Contains(out, want) {
						t.Errorf("result missing %q:\n%s", want, out)
					}
				}
				if got := proposalState(t, v, prID); got != tc.wantState {
					t.Errorf("proposal state = %s, want %s", got, tc.wantState)
				}
				asked := fc.asked()
				if len(asked) != 1 {
					t.Fatalf("forms shown = %d, want 1", len(asked))
				}
				for _, want := range []string{"APPLY", prID, "areas/crane", "(shared: crane)", "by extract", "seen in session", "with tests in tests/js+}"} {
					if !strings.Contains(asked[0], want) {
						t.Errorf("form message missing %q:\n%s", want, asked[0])
					}
				}
			})
		}
	}
}

func TestReviewWithoutElicitationKeepsOldBehaviour(t *testing.T) {
	for _, version := range versions {
		t.Run(version, func(t *testing.T) {
			cs, v := connectAt(t, version, nil)
			_, prID := pendingProposal(t, v)
			out, isErr := call(t, cs, "review", map[string]any{"id": prID, "action": "reject"})
			if isErr || !strings.HasPrefix(out, "Rejected "+prID) {
				t.Fatalf("reject: %s", out)
			}
			if got := proposalState(t, v, prID); got != "rejected" {
				t.Fatalf("state = %s", got)
			}
		})
	}
}

func TestReviewURLOnlyClientKeepsOldBehaviour(t *testing.T) {
	fc := &formClient{res: &mcp.ElicitResult{Action: "decline"}}
	cs, v := connectAt(t, "2026-07-28", &mcp.ClientOptions{
		ElicitationHandler: fc.handle,
		Capabilities:       &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapabilities{URL: &mcp.URLElicitationCapabilities{}}},
	})
	_, prID := pendingProposal(t, v)
	if out, isErr := call(t, cs, "review", map[string]any{"id": prID, "action": "apply"}); isErr || !strings.Contains(out, "Applied") {
		t.Fatalf("apply: %s", out)
	}
	if len(fc.asked()) != 0 {
		t.Fatal("a client with url mode only got a form")
	}
}

// TestReviewInputRequired drives the 2026-07-28 round trip by hand, so it
// can send answers that the SDK's client would not send.
func TestReviewInputRequired(t *testing.T) {
	ctx := context.Background()
	fc := &formClient{}
	cs, v := connectAt(t, "2026-07-28", &mcp.ClientOptions{
		ElicitationHandler: fc.handle,
		MultiRoundTrip:     &mcp.MultiRoundTripOptions{Disabled: true},
	})
	_, prID := pendingProposal(t, v)

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "review", Arguments: map[string]any{"id": prID, "action": "apply"}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.NeedsInput() || res.RequestState != "review "+prID {
		t.Fatalf("first call: needs input %v, state %q", res.NeedsInput(), res.RequestState)
	}
	form, ok := res.InputRequests[confirmKey].(*mcp.ElicitParams)
	if !ok || form.Mode != "form" {
		t.Fatalf("input request = %#v", res.InputRequests[confirmKey])
	}

	retry := func(state string, content map[string]any) (string, bool) {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{
			Name:           "review",
			Arguments:      map[string]any{"id": prID, "action": "apply"},
			RequestState:   state,
			InputResponses: mcp.InputResponseMap{confirmKey: &mcp.ElicitResult{Action: "accept", Content: content}},
		})
		if err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				b.WriteString(tc.Text)
			}
		}
		return b.String(), res.IsError
	}

	// An answer with another call's state changes nothing.
	if out, isErr := retry("review pr_other", map[string]any{"decision": "apply"}); !isErr || !strings.Contains(out, "nothing changed") {
		t.Fatalf("wrong state: %s", out)
	}
	// An answer outside the enum changes nothing.
	if out, isErr := retry("review "+prID, map[string]any{"decision": "yes"}); !isErr || !strings.Contains(out, "nothing changed") {
		t.Fatalf("bad decision: %s", out)
	}
	if got := proposalState(t, v, prID); got != "pending" {
		t.Fatalf("state = %s after bad answers", got)
	}
	if out, isErr := retry("review "+prID, map[string]any{"decision": "apply"}); isErr || !strings.Contains(out, "Applied") {
		t.Fatalf("good answer: %s", out)
	}
	if got := proposalState(t, v, prID); got != "applied" {
		t.Fatalf("state = %s", got)
	}
}

func TestReviewResolvedProposalShowsNoForm(t *testing.T) {
	fc := &formClient{res: &mcp.ElicitResult{Action: "accept", Content: map[string]any{"decision": "apply"}}}
	cs, v := connectAt(t, "2026-07-28", &mcp.ClientOptions{ElicitationHandler: fc.handle})
	_, prID := pendingProposal(t, v)
	if _, err := v.Resolve(context.Background(), prID, false); err != nil {
		t.Fatal(err)
	}
	if out, isErr := call(t, cs, "review", map[string]any{"id": prID, "action": "apply"}); !isErr || !strings.Contains(out, "is rejected") {
		t.Fatalf("resolved proposal: %s", out)
	}
	if len(fc.asked()) != 0 {
		t.Fatal("a resolved proposal got a form")
	}
}

func TestPoolRetractAsksTheUser(t *testing.T) {
	cases := []struct {
		name       string
		res        *mcp.ElicitResult
		wantStatus string
		wantOut    string
	}{
		{"accept retract", &mcp.ElicitResult{Action: "accept", Content: map[string]any{"decision": "retract"}}, store.StatusRetracted, "Retracted"},
		{"accept keep", &mcp.ElicitResult{Action: "accept", Content: map[string]any{"decision": "keep"}}, store.StatusActive, "The user chose keep."},
		{"decline", &mcp.ElicitResult{Action: "decline"}, store.StatusActive, "declined"},
		{"cancel", &mcp.ElicitResult{Action: "cancel"}, store.StatusActive, "cancelled"},
	}
	for _, version := range versions {
		for _, tc := range cases {
			t.Run(version+"/"+tc.name, func(t *testing.T) {
				ctx := context.Background()
				fc := &formClient{res: tc.res}
				cs, v := connectAt(t, version, &mcp.ClientOptions{ElicitationHandler: fc.handle})
				id, _ := pendingProposal(t, v)

				out, isErr := call(t, cs, "retract", map[string]any{"id": id, "reason": "moved to crates/js"})
				if isErr || !strings.Contains(out, tc.wantOut) {
					t.Fatalf("retract: %s", out)
				}
				p, err := v.Get(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				if p.Status != tc.wantStatus {
					t.Errorf("status = %s, want %s", p.Status, tc.wantStatus)
				}
				asked := fc.asked()
				if len(asked) != 1 || !strings.Contains(asked[0], `shared pool "crane"`) || !strings.Contains(asked[0], "moved to crates/js") {
					t.Fatalf("forms = %q", asked)
				}
			})
		}
	}
}

func TestOwnRetractShowsNoForm(t *testing.T) {
	for _, version := range versions {
		t.Run(version, func(t *testing.T) {
			fc := &formClient{res: &mcp.ElicitResult{Action: "decline"}}
			cs, v := connectAt(t, version, &mcp.ClientOptions{ElicitationHandler: fc.handle})
			p, _, err := v.Remember(context.Background(), store.RememberInput{Subject: "areas/phial", Text: "Uses Go 1.25"})
			if err != nil {
				t.Fatal(err)
			}
			if out, isErr := call(t, cs, "retract", map[string]any{"id": p.ID, "reason": "now Go 1.26"}); isErr || !strings.Contains(out, "Retracted") {
				t.Fatalf("retract: %s", out)
			}
			if len(fc.asked()) != 0 {
				t.Fatal("a retract in the user's own store got a form")
			}
		})
	}
}

// TestReviewOverStatelessHTTP checks the gate behind a stateless streamable
// HTTP handler, which 2026-07-28 needs. A 2026-07-28 client gets the form
// through the round trip. A stateless handler cannot send a request to a
// 2025-11-25 client and does not know its capabilities, so that client gets
// the old behaviour.
func TestReviewOverStatelessHTTP(t *testing.T) {
	cases := map[string]struct {
		forms     int
		wantState string
	}{
		"2026-07-28": {1, "rejected"},
		"2025-11-25": {0, "applied"},
	}
	for version, want := range cases {
		t.Run(version, func(t *testing.T) {
			m, err := tenant.New(t.TempDir(), rank.Default(), nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { m.Close() })
			v, err := m.View("jsp")
			if err != nil {
				t.Fatal(err)
			}
			srv := New(v)
			ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{Stateless: true}))
			t.Cleanup(ts.Close)

			fc := &formClient{res: &mcp.ElicitResult{Action: "accept", Content: map[string]any{"decision": "reject"}}}
			ctx := context.Background()
			cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, &mcp.ClientOptions{ElicitationHandler: fc.handle}).
				Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ts.URL}, &mcp.ClientSessionOptions{ProtocolVersion: version})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cs.Close() })
			if got := cs.InitializeResult().ProtocolVersion; got != version {
				t.Fatalf("negotiated %s", got)
			}

			p, _, err := v.Remember(ctx, store.RememberInput{Subject: "areas/phial", Text: "Uses Go 1.25"})
			if err != nil {
				t.Fatal(err)
			}
			pr, err := v.Propose(ctx, store.Proposal{TargetID: p.ID, Text: "Uses Go 1.26", Reason: "go.mod", ProposedBy: "extract"})
			if err != nil {
				t.Fatal(err)
			}
			if out, isErr := call(t, cs, "review", map[string]any{"id": pr.ID, "action": "apply"}); isErr {
				t.Fatalf("review: %s", out)
			}
			if got := len(fc.asked()); got != want.forms {
				t.Errorf("forms = %d, want %d", got, want.forms)
			}
			if got := proposalState(t, v, pr.ID); got != want.wantState {
				t.Errorf("state = %s, want %s", got, want.wantState)
			}
		})
	}
}

func TestPoolRetractWithoutElicitationKeepsOldBehaviour(t *testing.T) {
	for _, version := range versions {
		t.Run(version, func(t *testing.T) {
			cs, v := connectAt(t, version, nil)
			id, _ := pendingProposal(t, v)
			if out, isErr := call(t, cs, "retract", map[string]any{"id": id, "reason": "gone"}); isErr || !strings.Contains(out, "Retracted") {
				t.Fatalf("retract: %s", out)
			}
		})
	}
}
