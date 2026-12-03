package extract

import (
	"context"
	"regexp"
	"testing"

	"github.com/jaspermayone/phial/internal/rank"
	"github.com/jaspermayone/phial/internal/store"
	"github.com/jaspermayone/phial/internal/tenant"
)

func TestReviewBulk(t *testing.T) {
	ctx := context.Background()
	v := view(t)
	keep := seed(t, v, "authored", "phial deploys to alastor and is served at phial.hogwarts.dev")
	dup := seed(t, v, "extracted", "phial is deployed on alastor")
	near := seed(t, v, "extracted", "phial runs on alastor")
	other := seed(t, v, "extracted", "phial-client syncs every five minutes")
	gone := seed(t, v, "extracted", "phial stores data in SQLite")
	gone2 := seed(t, v, "extracted", "phial keeps its data in SQLite files")

	retract := func(target, kept *store.Phial, reason string) *store.Proposal {
		p, err := v.Propose(ctx, store.Proposal{Action: "retract", TargetID: target.ID,
			Text: "Repeats " + kept.ID + ": " + kept.Text, Reason: reason, ProposedBy: "dedupe"})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	clean := retract(dup, keep, "duplicate of "+keep.ID+" (duplicate): same fact")
	suspect := retract(near, keep, "duplicate of "+keep.ID+" (a_contains_b): these are distinct claims")
	stale := retract(gone2, gone, "duplicate of "+gone.ID+" (duplicate): same fact")
	// Another proposer: never touched.
	human, err := v.Propose(ctx, store.Proposal{TargetID: other.ID, Text: "phial-client syncs every minute", Reason: "duplicate wording", ProposedBy: "jsp"})
	if err != nil {
		t.Fatal(err)
	}
	// The kept phial of stale is gone, so its apply must fail and the pass go on.
	if _, err := v.Retract(ctx, gone.ID, "test"); err != nil {
		t.Fatal(err)
	}

	excl := regexp.MustCompile(`(?i)distinct|differ`)

	// Dry run: lists, changes nothing.
	res, err := ReviewBulk(ctx, v, BulkOptions{By: "dedupe", Action: "retract", Exclude: excl, Accept: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Pending != 4 || res.Selected != 2 || res.Done != 0 {
		t.Fatalf("dry run: %+v", res)
	}
	if ps, _ := v.Proposals(ctx, "pending", 10); len(ps) != 4 {
		t.Fatalf("dry run resolved proposals: %d pending", len(ps))
	}

	// Reject the suspect one first.
	res, err = ReviewBulk(ctx, v, BulkOptions{By: "dedupe", Match: excl, Apply: true})
	if err != nil || res.Selected != 1 || res.Done != 1 {
		t.Fatalf("reject: %+v %v", res, err)
	}
	// Then apply the rest.
	res, err = ReviewBulk(ctx, v, BulkOptions{By: "dedupe", Action: "retract", Accept: true, Apply: true})
	if err != nil || res.Selected != 2 || res.Done != 1 || res.Failed != 1 {
		t.Fatalf("apply: %+v %v", res, err)
	}

	state := func(id string) string {
		p, err := v.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return p.Status
	}
	if state(dup.ID) != store.StatusRetracted {
		t.Errorf("clean duplicate %s not retracted: %s", clean.ID, state(dup.ID))
	}
	if state(near.ID) != store.StatusActive {
		t.Errorf("suspect %s retracted", suspect.ID)
	}
	if state(gone2.ID) != store.StatusActive {
		t.Errorf("stale %s retracted although its kept phial is gone", stale.ID)
	}
	ps, _ := v.Proposals(ctx, "pending", 10)
	ids := map[string]bool{}
	for _, p := range ps {
		ids[p.ID] = true
	}
	if len(ps) != 2 || !ids[human.ID] || !ids[stale.ID] {
		t.Fatalf("pending after bulk: %+v", ps)
	}
}

func TestReviewBulkNeedsProposer(t *testing.T) {
	if _, err := ReviewBulk(context.Background(), view(t), BulkOptions{}); err == nil {
		t.Fatal("no error without By")
	}
}

func TestReviewBulkFilters(t *testing.T) {
	ctx := context.Background()
	v := view(t)
	a := seed(t, v, "authored", "phial deploys to alastor")
	b := seed(t, v, "extracted", "phial is on alastor")
	c := seed(t, v, "extracted", "phial runs on alastor host")
	if _, err := v.Propose(ctx, store.Proposal{Action: "retract", TargetID: b.ID, Text: "Repeats " + a.ID + ": " + a.Text,
		Reason: "duplicate: same fact", ProposedBy: "dedupe"}); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Propose(ctx, store.Proposal{Action: "retract", TargetID: c.ID, Text: "Repeats " + a.ID + ": " + a.Text,
		Reason: "duplicate: same fact, but distinct host", ProposedBy: "dedupe"}); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Propose(ctx, store.Proposal{TargetID: a.ID, Text: "phial deploys to alastor via deploy-rs",
		Reason: "duplicate: refines", ProposedBy: "dedupe"}); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		o    BulkOptions
		want int
	}{
		{"all", BulkOptions{By: "dedupe"}, 3},
		{"supersede only", BulkOptions{By: "dedupe", Action: "supersede"}, 1},
		{"match and exclude", BulkOptions{By: "dedupe", Match: regexp.MustCompile(`same fact`), Exclude: regexp.MustCompile(`distinct`)}, 1},
		{"other proposer", BulkOptions{By: "jsp"}, 0},
	}
	for _, tc := range cases {
		res, err := ReviewBulk(ctx, v, tc.o)
		if err != nil || res.Selected != tc.want {
			t.Errorf("%s: selected %d, want %d (%v)", tc.name, res.Selected, tc.want, err)
		}
	}

	// A cancelled context resolves nothing and returns its error.
	// Ctrl-C after the first resolve stops the pass before the next one.
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	logs := 0
	res, err := ReviewBulk(cctx, v, BulkOptions{By: "dedupe", Action: "retract", Accept: true, Apply: true,
		Log: func(string, ...any) {
			logs++
			if logs == 2 { // the second proposal is listed after the first resolved
				cancel()
			}
		}})
	if err == nil || res.Done != 1 || res.Selected != 2 {
		t.Fatalf("cancelled: %+v %v", res, err)
	}
	if ps, _ := v.Proposals(ctx, "pending", 10); len(ps) != 2 {
		t.Fatalf("cancelled run: %d pending, want 2", len(ps))
	}
}

func TestReviewBulkSkipsPools(t *testing.T) {
	ctx := context.Background()
	m, err := tenant.New(t.TempDir(), rank.Default(), []tenant.Pool{
		{Name: "crane", Members: []string{"jsp"}, Subjects: []string{"areas/crane"}},
	}, []string{"jsp"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	v, err := m.View("jsp")
	if err != nil {
		t.Fatal(err)
	}
	a, _, _ := v.Remember(ctx, store.RememberInput{Subject: "areas/crane", Kind: "fact", Text: "crane ships on Fridays"})
	b, _, _ := v.Remember(ctx, store.RememberInput{Subject: "areas/crane", Kind: "fact", Text: "crane releases every Friday"})
	p, err := v.Propose(ctx, store.Proposal{Action: "retract", TargetID: b.ID, Text: "Repeats " + a.ID + ": " + a.Text, Reason: "duplicate", ProposedBy: "dedupe"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := ReviewBulk(ctx, v, BulkOptions{By: "dedupe", Accept: true, Apply: true})
	if err != nil || res.Selected != 0 {
		t.Fatalf("pool proposal selected: %+v %v", res, err)
	}
	if got, _ := v.Proposals(ctx, "pending", 10); len(got) != 1 || got[0].ID != p.ID || got[0].Pool != "crane" {
		t.Fatalf("pool proposal changed: %+v", got)
	}
	if _, err := ReviewBulk(ctx, v, BulkOptions{By: "dedupe", Action: "merge"}); err == nil {
		t.Fatal("accepted an unknown action")
	}
}
