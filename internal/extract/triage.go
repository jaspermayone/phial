package extract

import (
	"context"
	"fmt"
	"strings"

	"github.com/jaspermayone/phial/internal/store"
	"github.com/jaspermayone/phial/internal/tenant"
)

// TriageResult counts what Triage did with the pending proposals.
type TriageResult struct {
	Pending   int
	Kept      int // still a proposal: restates the phial and changes it
	Confirmed int // rejected, and the target confirmed: it said the same
	New       int // rejected, and remembered as a new phial: a sibling fact
	Skipped   int // no target text to compare against
}

// Triage re-sorts the pending proposals with Classify, for proposals made
// before the coverage rule existed. Without apply it only counts.
func Triage(ctx context.Context, v *tenant.View, apply bool, log func(string, ...any)) (TriageResult, error) {
	var res TriageResult
	ps, err := v.Proposals(ctx, "pending", 10000)
	if err != nil {
		return res, err
	}
	res.Pending = len(ps)
	for _, p := range ps {
		if !triageable(p) {
			res.Skipped++
			continue
		}
		cov, cont := store.Compare(p.Target.Text, p.Text)
		class := Classify(cov, cont)
		log("%s %-7s cov=%.2f cont=%.2f %s: %.80s", p.ID, class, cov, cont, p.Subject, p.Text)
		switch class {
		case "propose":
			res.Kept++
			continue
		case "confirm":
			res.Confirmed++
			if !apply {
				continue
			}
			if _, err := v.Resolve(ctx, p.ID, false); err != nil {
				return res, fmt.Errorf("reject %s: %w", p.ID, err)
			}
			if _, err := v.ConfirmAs(ctx, p.TargetID, Actor); err != nil {
				return res, fmt.Errorf("confirm %s: %w", p.TargetID, err)
			}
		default:
			res.New++
			if !apply {
				continue
			}
			if _, err := v.Resolve(ctx, p.ID, false); err != nil {
				return res, fmt.Errorf("reject %s: %w", p.ID, err)
			}
			if _, _, err := v.Remember(ctx, store.RememberInput{
				Subject: p.Subject, Kind: p.Kind, Text: p.Text, Paths: p.Paths,
				Origin: "extracted", Actor: Actor,
				Provenance: store.Provenance{SessionID: p.SessionID, Source: "triage of " + p.ID},
			}); err != nil {
				return res, fmt.Errorf("remember for %s: %w", p.ID, err)
			}
		}
	}
	return res, nil
}

// judgeTriageBatch is how many proposals go to the judge in one call.
const judgeTriageBatch = 30

// TriageJudge re-sorts pending supersede proposals with the judge, which
// compares meaning instead of words. Same: rejected, and the target is
// confirmed. New: rejected, and the text is remembered as a new phial.
// Refines and contradicts stay for a person. Without apply it only counts.
func TriageJudge(ctx context.Context, client LLM, v *tenant.View, apply bool, log func(string, ...any)) (TriageResult, error) {
	var res TriageResult
	ps, err := v.Proposals(ctx, "pending", 10000)
	if err != nil {
		return res, err
	}
	res.Pending = len(ps)
	var todo []store.Proposal
	for _, p := range ps {
		if !triageable(p) {
			res.Skipped++
			continue
		}
		todo = append(todo, p)
	}
	for start := 0; start < len(todo); start += judgeTriageBatch {
		batch := todo[start:min(start+judgeTriageBatch, len(todo))]
		items := make([]JudgeItem, len(batch))
		for i, p := range batch {
			items[i] = JudgeItem{Text: p.Text, Near: []store.Phial{*p.Target}}
		}
		verdicts, err := Judge(ctx, client, items)
		if err != nil {
			return res, err
		}
		for i, p := range batch {
			vd, ok := verdicts[i]
			if !ok || (vd.Inference && vd.Verdict == VerdictNew) {
				res.Skipped++
				continue
			}
			log("%s %-11s %s: %.80s  (%s)", p.ID, vd.Verdict, p.Subject, p.Text, vd.Note)
			switch vd.Verdict {
			case VerdictRefines, VerdictContradicts:
				res.Kept++
			case VerdictSame:
				res.Confirmed++
				if !apply {
					continue
				}
				if _, err := v.Resolve(ctx, p.ID, false); err != nil {
					log("%s: reject failed: %v", p.ID, err)
					continue
				}
				if _, err := v.ConfirmAs(ctx, p.TargetID, Actor); err != nil {
					log("%s: confirm of %s failed: %v", p.ID, p.TargetID, err)
				}
			default:
				res.New++
				if !apply {
					continue
				}
				if _, err := v.Resolve(ctx, p.ID, false); err != nil {
					log("%s: reject failed: %v", p.ID, err)
					continue
				}
				if _, _, err := v.Remember(ctx, store.RememberInput{
					Subject: p.Subject, Kind: p.Kind, Text: p.Text, Paths: p.Paths,
					Origin: "extracted", Actor: Actor,
					Provenance: store.Provenance{SessionID: p.SessionID, Source: "judge triage of " + p.ID},
				}); err != nil {
					log("%s: remember failed: %v", p.ID, err)
				}
			}
		}
	}
	return res, nil
}

// triageable reports whether a triage pass may resolve a proposal: a
// supersede of an active phial. Retracts (from dedupe) and CONFLICT
// proposals always wait for a person.
func triageable(p store.Proposal) bool {
	return p.Action == "supersede" && !strings.HasPrefix(p.Reason, "CONFLICT:") &&
		p.Target != nil && p.Target.Text != "" && p.Target.Status == store.StatusActive
}
