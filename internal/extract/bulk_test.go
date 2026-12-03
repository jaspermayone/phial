package extract

import (
	"context"
	"regexp"
	"testing"

	"github.com/jaspermayone/phial/internal/store"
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
