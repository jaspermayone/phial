package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestProposeLimitsText(t *testing.T) {
	s, _ := open(t)
	ctx := context.Background()
	p := remember(t, s, RememberInput{Subject: "areas/x", Text: "Short fact"})
	long := strings.Repeat("a", MaxProposalText+1)
	for name, pr := range map[string]Proposal{
		"supersede text":    {TargetID: p.ID, Text: long},
		"mcp retract text":  {TargetID: p.ID, Action: "retract", Text: long, Reason: "r", Source: SourceMCP},
		"reason":            {TargetID: p.ID, Text: "Short fact, changed", Reason: long},
		"retract reason":    {TargetID: p.ID, Action: "retract", Text: "Repeats ph_x: y", Reason: long},
		"unknown source":    {TargetID: p.ID, Text: "Short fact, changed", Source: "web"},
		"unknown kind":      {TargetID: p.ID, Text: "Short fact, changed", Kind: "rumour"},
		"mcp retract no rs": {TargetID: p.ID, Action: "retract", Text: "gone", Source: SourceMCP},
	} {
		if _, err := s.Propose(ctx, pr); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
	// A dedupe retract quotes the kept phial, which can be long. Apply does
	// not write that text.
	if _, err := s.Propose(ctx, Proposal{TargetID: p.ID, Action: "retract", Text: "Repeats ph_x: " + long, Reason: "dup", ProposedBy: "dedupe"}); err != nil {
		t.Fatalf("dedupe retract with a long quote: %v", err)
	}
	if _, err := s.Propose(ctx, Proposal{TargetID: p.ID, Text: strings.Repeat("b", MaxProposalText)}); err != nil {
		t.Fatalf("text at the limit: %v", err)
	}
}

func TestProposeCapsPendingMCPProposals(t *testing.T) {
	s, _ := open(t)
	ctx := context.Background()
	p := remember(t, s, RememberInput{Subject: "areas/x", Text: "Builds with cargo"})
	for i := range MaxPendingMCP {
		if _, err := s.Propose(ctx, Proposal{TargetID: p.ID, Text: fmt.Sprintf("Builds with tool %d", i), ProposedBy: "agent", Source: SourceMCP}); err != nil {
			t.Fatalf("proposal %d: %v", i, err)
		}
	}
	_, err := s.Propose(ctx, Proposal{TargetID: p.ID, Text: "Builds with one more tool", ProposedBy: "agent", Source: SourceMCP})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "pending proposals") {
		t.Fatalf("over the cap: %v", err)
	}
	// Other proposers, and extraction, are not counted against it.
	if _, err := s.Propose(ctx, Proposal{TargetID: p.ID, Text: "Builds with make", ProposedBy: "ana", Source: SourceMCP}); err != nil {
		t.Fatalf("another proposer: %v", err)
	}
	if _, err := s.Propose(ctx, Proposal{TargetID: p.ID, Text: "Builds with ninja", ProposedBy: "extract"}); err != nil {
		t.Fatalf("extraction: %v", err)
	}
	// A resolved proposal frees a place.
	ps := must(s.Proposals(ctx, "", 100))
	for _, pr := range ps {
		if pr.ProposedBy == "agent" {
			must(s.Resolve(ctx, pr.ID, false, "jsp"))
			break
		}
	}
	if _, err := s.Propose(ctx, Proposal{TargetID: p.ID, Text: "Builds with one more tool", ProposedBy: "agent", Source: SourceMCP}); err != nil {
		t.Fatalf("after a reject: %v", err)
	}
}

func TestProposeDuplicateCheckUsesAction(t *testing.T) {
	s, _ := open(t)
	ctx := context.Background()
	p := remember(t, s, RememberInput{Subject: "areas/x", Text: "Builds with cargo"})
	sup := must(s.Propose(ctx, Proposal{TargetID: p.ID, Text: "moved to bazel", Reason: "moved to bazel", Source: SourceMCP, ProposedBy: "agent"}))
	ret := must(s.Propose(ctx, Proposal{TargetID: p.ID, Action: "retract", Text: "moved to bazel", Reason: "moved to bazel", Source: SourceMCP, ProposedBy: "agent"}))
	if sup.ID == ret.ID || sup.Action != "supersede" || ret.Action != "retract" {
		t.Fatalf("supersede %s (%s), retract %s (%s)", sup.ID, sup.Action, ret.ID, ret.Action)
	}
	again := must(s.Propose(ctx, Proposal{TargetID: p.ID, Action: "retract", Text: "moved to bazel", Reason: "moved to bazel", Source: SourceMCP, ProposedBy: "agent"}))
	if again.ID != ret.ID {
		t.Fatalf("the same retract filed twice: %s and %s", ret.ID, again.ID)
	}
}

func TestResolveMCPRetractDoesNotParseTheReason(t *testing.T) {
	s, _ := open(t)
	ctx := context.Background()
	p := remember(t, s, RememberInput{Subject: "areas/x", Text: "Builds with cargo"})
	reason := "Repeats ph_000000000000000000000000: nothing"
	pr := must(s.Propose(ctx, Proposal{TargetID: p.ID, Action: "retract", Text: reason, Reason: reason, Source: SourceMCP, ProposedBy: "agent"}))
	if pr.Source != SourceMCP {
		t.Fatalf("source = %q", pr.Source)
	}
	if _, err := s.Resolve(ctx, pr.ID, true, "jsp"); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := must(s.Get(ctx, p.ID)); got.Status != StatusRetracted || got.RetractReason != reason {
		t.Fatalf("phial = %+v", got)
	}
}

func TestResolveSupersedeOrigin(t *testing.T) {
	s, _ := open(t)
	ctx := context.Background()
	for _, tc := range []struct {
		source, want string
	}{{"", "extracted"}, {SourceMCP, "authored"}} {
		p := remember(t, s, RememberInput{Subject: "areas/x", Text: "Builds with cargo " + tc.want})
		pr := must(s.Propose(ctx, Proposal{TargetID: p.ID, Text: "Builds with bazel " + tc.want, Source: tc.source, ProposedBy: "agent"}))
		np := must(s.Resolve(ctx, pr.ID, true, "jsp"))
		if np.Origin != tc.want {
			t.Errorf("source %q: origin = %s, want %s", tc.source, np.Origin, tc.want)
		}
	}
}

// TestResolveApplyAndRejectRace runs an apply and a reject of one proposal
// at once. The proposal's state and the target must agree.
func TestResolveApplyAndRejectRace(t *testing.T) {
	s, _ := open(t)
	ctx := context.Background()
	for i := range 10 {
		p := remember(t, s, RememberInput{Subject: "areas/x", Text: fmt.Sprintf("Fact number %d", i)})
		pr := must(s.Propose(ctx, Proposal{TargetID: p.ID, Text: fmt.Sprintf("Fact number %d, refined", i)}))
		var wg sync.WaitGroup
		for _, apply := range []bool{true, false} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = s.Resolve(ctx, pr.ID, apply, "jsp")
			}()
		}
		wg.Wait()
		got := must(s.GetProposal(ctx, pr.ID))
		target := must(s.Get(ctx, p.ID))
		superseded := target.Status == StatusSuperseded
		if (got.State == "applied") != superseded {
			t.Fatalf("round %d: proposal %s, target %s", i, got.State, target.Status)
		}
	}
}

func TestResolveTwiceFails(t *testing.T) {
	s, _ := open(t)
	ctx := context.Background()
	p := remember(t, s, RememberInput{Subject: "areas/x", Text: "Builds with cargo"})
	pr := must(s.Propose(ctx, Proposal{TargetID: p.ID, Text: "Builds with bazel"}))
	must(s.Resolve(ctx, pr.ID, true, "jsp"))
	if _, err := s.Resolve(ctx, pr.ID, true, "jsp"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("second apply: %v", err)
	}
}
