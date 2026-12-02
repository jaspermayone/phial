package store

import (
	"context"
	"testing"
	"time"
)

func countOf(cs []Count, key string) int {
	for _, c := range cs {
		if c.Key == key {
			return c.Count
		}
	}
	return 0
}

func TestUsage(t *testing.T) {
	s, c := open(t)
	ctx := context.Background()

	// An old serve that falls outside the window.
	old := remember(t, s, RememberInput{Subject: "topics/a", Kind: "fact", Text: "old fact"})
	if err := s.RecordReceipts(ctx, "recall", []string{old.ID}); err != nil {
		t.Fatal(err)
	}
	c.add(48 * time.Hour)

	a := remember(t, s, RememberInput{Subject: "topics/a", Kind: "decision", Text: "alpha", Actor: "me"})
	b := remember(t, s, RememberInput{Subject: "topics/b", Kind: "fact", Text: "beta", Origin: "extracted", Actor: "extract"})
	never := remember(t, s, RememberInput{Subject: "topics/b", Kind: "fact", Text: "never served", Origin: "extracted", Actor: "extract"})
	gone := remember(t, s, RememberInput{Subject: "topics/a", Kind: "fact", Text: "gone"})
	if _, err := s.Retract(ctx, gone.ID, "wrong", "me"); err != nil {
		t.Fatal(err)
	}
	since := c.t.Add(-time.Hour)

	for i := 0; i < 3; i++ {
		if err := s.RecordReceipts(ctx, "recall", []string{a.ID}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RecordReceipts(ctx, "get_context", []string{a.ID, b.ID}); err != nil {
		t.Fatal(err)
	}

	if _, err := s.PutSessions(ctx, []Session{
		{ID: "claude-code:1", Source: "claude-code", Turns: []Turn{{Index: 0, Role: "user", Text: "hi"}}},
		{ID: "claude-code:2", Source: "claude-code", Turns: []Turn{{Index: 0, Role: "user", Text: "hi"}}},
		{ID: "entire:3", Source: "entire", Turns: []Turn{{Index: 0, Role: "user", Text: "hi"}}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkExtracted(ctx, "claude-code:1", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkExtracted(ctx, "entire:3", "boom"); err != nil {
		t.Fatal(err)
	}

	if _, err := s.Propose(ctx, Proposal{TargetID: a.ID, Text: "alpha two", ProposedBy: "extract"}); err != nil {
		t.Fatal(err)
	}
	p2, err := s.Propose(ctx, Proposal{TargetID: b.ID, Text: "beta two", ProposedBy: "extract"})
	if err != nil {
		t.Fatal(err)
	}
	c.add(2 * time.Hour)
	if _, err := s.Resolve(ctx, p2.ID, true, "me"); err != nil {
		t.Fatal(err)
	}

	u, err := s.Usage(ctx, since, 5)
	if err != nil {
		t.Fatal(err)
	}

	// Store.
	if u.Store.Retracted != 1 || u.Store.Superseded != 1 {
		t.Errorf("status counts: %+v", u.Store)
	}
	if u.Store.Active != 4 { // old, a, never, and beta two
		t.Errorf("active = %d", u.Store.Active)
	}
	if countOf(u.Store.ActiveOrigin, "extracted") < 1 || countOf(u.Store.ActiveKind, "decision") != 1 {
		t.Errorf("origin or kind: %+v %+v", u.Store.ActiveOrigin, u.Store.ActiveKind)
	}

	// Use: 3 recall + 2 get_context in the window; the old receipt is out.
	if u.Serve.Total != 5 {
		t.Errorf("serve total = %d", u.Serve.Total)
	}
	if countOf(u.Serve.BySurface, "recall") != 3 || countOf(u.Serve.BySurface, "get_context") != 2 {
		t.Errorf("by surface: %+v", u.Serve.BySurface)
	}
	if len(u.Serve.Top) == 0 || u.Serve.Top[0].ID != a.ID || u.Serve.Top[0].Count != 4 {
		t.Errorf("top: %+v", u.Serve.Top)
	}
	// "never served" is all time and counts active phials only: never, beta two (old was served).
	if u.Serve.NeverServed != 2 {
		t.Errorf("never served = %d", u.Serve.NeverServed)
	}
	if countOf(u.Serve.NeverSubjects, "topics/b") != 2 {
		t.Errorf("never subjects: %+v", u.Serve.NeverSubjects)
	}
	_ = never
	served := map[string]OriginUse{}
	for _, o := range u.Serve.ServedByOrigin {
		served[o.Origin] = o
	}
	if served["authored"].Served != 1 { // only a: old fell out of the window
		t.Errorf("authored served: %+v", served)
	}

	// Extraction.
	var cc, en SourceExtraction
	for _, x := range u.Extraction.Sessions {
		switch x.Source {
		case "claude-code":
			cc = x
		case "entire":
			en = x
		}
	}
	if cc.Uploaded != 2 || cc.Extracted != 1 || cc.Pending != 1 || cc.Failed != 0 {
		t.Errorf("claude-code: %+v", cc)
	}
	if en.Uploaded != 1 || en.Failed != 1 || en.Extracted != 0 {
		t.Errorf("entire: %+v", en)
	}
	if countOf(u.Extraction.Ledger, "remember") != 2 {
		t.Errorf("extract ledger: %+v", u.Extraction.Ledger)
	}

	// Review: one applied, one pending that is 2 hours old.
	if countOf(u.Review.ByState, "pending") != 1 || u.Review.Applied != 1 || u.Review.Resolved != 1 || u.Review.ApplyRate != 1 {
		t.Errorf("review: %+v", u.Review)
	}
	if u.Review.OldestPending == nil || u.Review.OldestAgeHours < 1.9 || u.Review.OldestAgeHours > 2.1 {
		t.Errorf("oldest pending: %+v", u.Review)
	}
	if countOf(u.Review.PendingBy, "topics/a") != 1 {
		t.Errorf("pending by subject: %+v", u.Review.PendingBy)
	}

	// Ledger: actor extract has remember x2 and propose x2 in the window.
	n := map[string]int{}
	for _, l := range u.Ledger {
		n[l.Actor+"/"+l.Action] += l.Count
	}
	if n["extract/remember"] != 2 || n["extract/propose"] != 2 {
		t.Errorf("ledger: %+v", n)
	}
}

func TestUsageEmpty(t *testing.T) {
	s, c := open(t)
	u, err := s.Usage(context.Background(), c.t.Add(-time.Hour), 0)
	if err != nil {
		t.Fatal(err)
	}
	if u.Store.Active != 0 || u.Serve.Total != 0 || u.Review.OldestPending != nil {
		t.Errorf("%+v", u)
	}
}

func TestUsageWindowEdge(t *testing.T) {
	s, c := open(t)
	ctx := context.Background()
	p := remember(t, s, RememberInput{Subject: "topics/a", Kind: "fact", Text: "edge"})
	// A receipt at 12:00:00.75 must count in a window that starts at 12:00:00.7.
	c.t = c.t.Add(750 * time.Millisecond)
	if err := s.RecordReceipts(ctx, "recall", []string{p.ID}); err != nil {
		t.Fatal(err)
	}
	u, err := s.Usage(ctx, c.t.Add(-50*time.Millisecond), 5)
	if err != nil {
		t.Fatal(err)
	}
	if u.Serve.Total != 1 {
		t.Errorf("serve total = %d, want 1", u.Serve.Total)
	}
	if u.Serve.Top == nil || u.Extraction.Sessions == nil {
		t.Error("empty lists must be empty slices, not nil")
	}
}
