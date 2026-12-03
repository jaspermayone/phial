package extract

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"github.com/jaspermayone/phial/internal/store"
	"github.com/jaspermayone/phial/internal/tenant"
)

// BulkOptions selects pending proposals for ReviewBulk. By is required, so
// a bulk pass never touches proposals from extraction or a person by
// accident.
type BulkOptions struct {
	By      string         // proposed_by to match, e.g. "dedupe"
	Action  string         // "supersede" or "retract"; empty matches both
	Match   *regexp.Regexp // only proposals whose reason matches; nil matches all
	Exclude *regexp.Regexp // skip proposals whose reason matches; nil skips none
	Accept  bool           // true applies the selected proposals, false rejects them
	Apply   bool           // resolve; without it only list
	Log     func(string, ...any)
}

// BulkResult counts what ReviewBulk did.
type BulkResult struct {
	Pending  int // pending proposals seen
	Selected int // matched the options
	Done     int // resolved
	Failed   int // resolve failed; the proposal stays pending
}

// ReviewBulk applies or rejects every pending proposal that the options
// select. Proposals in shared pools are left alone. A resolve refused for
// its proposal, such as a retract whose kept phial is gone, is logged and
// the pass goes on; any other error, or a cancelled ctx, stops the pass.
func ReviewBulk(ctx context.Context, v *tenant.View, o BulkOptions) (BulkResult, error) {
	var res BulkResult
	if o.By == "" {
		return res, fmt.Errorf("%w: a bulk review needs the proposer (--by)", store.ErrInvalid)
	}
	if o.Action != "" && o.Action != "supersede" && o.Action != "retract" {
		return res, fmt.Errorf("%w: action %q is not supersede or retract", store.ErrInvalid, o.Action)
	}
	if o.Log == nil {
		o.Log = func(string, ...any) {}
	}
	ps, err := v.Proposals(ctx, "pending", 100000)
	if err != nil {
		return res, err
	}
	res.Pending = len(ps)
	verb := "reject"
	if o.Accept {
		verb = "apply"
	}
	for _, p := range ps {
		if p.Pool != "" || p.ProposedBy != o.By || (o.Action != "" && p.Action != o.Action) {
			continue
		}
		if o.Match != nil && !o.Match.MatchString(p.Reason) {
			continue
		}
		if o.Exclude != nil && o.Exclude.MatchString(p.Reason) {
			continue
		}
		res.Selected++
		o.Log("%s %s %s %s %s: %s", verb, p.ID, p.Action, p.TargetID, p.Subject, oneLine(p.Reason))
		if !o.Apply {
			continue
		}
		if err := ctx.Err(); err != nil {
			return res, err
		}
		// A resolve that has started finishes, so Ctrl-C never stops one
		// half way.
		if _, err := v.Resolve(context.WithoutCancel(ctx), p.ID, o.Accept); err != nil {
			if !errors.Is(err, store.ErrInvalid) && !errors.Is(err, store.ErrNotActive) && !errors.Is(err, tenant.ErrReadOnly) {
				// Not about this proposal (a closed or busy database): stop.
				return res, fmt.Errorf("proposal %s: %w", p.ID, err)
			}
			res.Failed++
			o.Log("  failed %s: %v", p.ID, err)
			continue
		}
		res.Done++
	}
	return res, nil
}
