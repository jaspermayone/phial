package extract

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/jaspermayone/phial/internal/rank"
	"github.com/jaspermayone/phial/internal/store"
	"github.com/jaspermayone/phial/internal/tenant"
)

// fakeLLM answers by system prompt: extraction returns cands, the judge
// answers from verdicts (keyed by a word in the candidate text), and the
// pair judge from pairs (keyed by pair number).
type fakeLLM struct {
	cands    []Candidate
	verdicts map[string]string // candidate substring -> verdict
	judgeErr error
	pairs    map[int]string
	calls    map[string]int
}

var (
	candRe = regexp.MustCompile(`(?m)^CANDIDATE (\d+): (.*)$`)
	nearRe = regexp.MustCompile(`(?m)^  \[(ph_[0-9a-f]+)\]`)
)

func (f *fakeLLM) Complete(_ context.Context, system, user string, _ int) (string, error) {
	if f.calls == nil {
		f.calls = map[string]int{}
	}
	switch system {
	case judgeSystem:
		f.calls["judge"]++
		if f.judgeErr != nil {
			return "", f.judgeErr
		}
		var out []Verdict
		blocks := candRe.FindAllStringSubmatchIndex(user, -1)
		for k, m := range blocks {
			end := len(user)
			if k+1 < len(blocks) {
				end = blocks[k+1][0]
			}
			text := user[m[4]:m[5]]
			ids := nearRe.FindAllStringSubmatch(user[m[1]:end], -1)
			for key, verdict := range f.verdicts {
				if strings.Contains(text, key) {
					v := Verdict{Index: k, Verdict: verdict, Note: "test"}
					if verdict != VerdictNew && len(ids) > 0 {
						v.Target = ids[0][1]
					}
					out = append(out, v)
				}
			}
		}
		b, _ := json.Marshal(out)
		return string(b), nil
	case pairSystem:
		f.calls["pairs"]++
		var out []pairVerdict
		for i, v := range f.pairs {
			out = append(out, pairVerdict{Index: i, Verdict: v, Note: "test"})
		}
		b, _ := json.Marshal(out)
		return string(b), nil
	}
	f.calls["extract"]++
	b, _ := json.Marshal(f.cands)
	return string(b), nil
}

func view(t *testing.T) *tenant.View {
	t.Helper()
	m, err := tenant.New(t.TempDir(), rank.Default(), nil, []string{"jsp"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	v, err := m.View("jsp")
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func seed(t *testing.T, v *tenant.View, origin, text string) *store.Phial {
	t.Helper()
	p, _, err := v.Remember(context.Background(), store.RememberInput{Subject: "areas/phial", Kind: "fact", Text: text, Origin: origin})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func session() store.Session {
	return store.Session{ID: "claude-code:s1", Source: "claude-code", Turns: []store.Turn{{Role: "user", Text: "some work"}}}
}

func TestSessionJudge(t *testing.T) {
	ctx := context.Background()
	v := view(t)
	deploy := seed(t, v, "authored", "phial deploys to alastor and is served at phial.hogwarts.dev behind Traefik")
	model := seed(t, v, "extracted", "phial extraction uses Claude Haiku through the Anthropic provider with a server key")

	f := &fakeLLM{
		cands: []Candidate{
			// The phial says all of it: confirmed by the word rule, no judge.
			{Text: "phial deploys to alastor and is served at phial.hogwarts.dev behind Traefik", Subject: "areas/phial", Kind: "fact"},
			// A rewording: the judge says same.
			{Text: "Extraction in phial calls Claude Haiku via the Anthropic provider using the server's key", Subject: "areas/phial", Kind: "fact"},
			// Disagrees with a phial a person recorded.
			{Text: "phial deploys to nymphadora and is served at phial.hogwarts.dev behind Caddy", Subject: "areas/phial", Kind: "fact"},
			// Shares nothing: new, no judge.
			{Text: "The web UI ships a dark theme by default", Subject: "areas/phial", Kind: "fact"},
		},
		verdicts: map[string]string{"Extraction in phial": VerdictSame, "nymphadora": VerdictContradicts},
	}
	res, err := Session(ctx, f, v, session())
	if err != nil {
		t.Fatal(err)
	}
	if res.Confirmed != 2 || res.Proposed != 1 || res.Conflicts != 1 || res.Created != 1 || res.Judged != 2 {
		t.Fatalf("result = %+v", res)
	}
	if f.calls["judge"] != 1 {
		t.Fatalf("judge calls = %d, want 1 for the whole session", f.calls["judge"])
	}
	ps, err := v.Proposals(ctx, "pending", 10)
	if err != nil || len(ps) != 1 {
		t.Fatalf("proposals = %v, %v", ps, err)
	}
	p := ps[0]
	if p.TargetID != deploy.ID || !strings.HasPrefix(p.Reason, "CONFLICT:") || !strings.Contains(p.Reason, "recorded by jsp") {
		t.Fatalf("conflict proposal = %+v", p)
	}
	got, _ := v.Get(ctx, deploy.ID)
	if got.Status != store.StatusActive || got.Text != deploy.Text {
		t.Fatalf("a conflict changed the recorded phial: %+v", got)
	}
	_ = model
}

func TestSessionJudgeFailureFallsBack(t *testing.T) {
	ctx := context.Background()
	v := view(t)
	seed(t, v, "extracted", "phial extraction uses Claude Haiku through the Anthropic provider")
	f := &fakeLLM{
		cands: []Candidate{
			// Covers the phial's words and adds some: the word rule proposes.
			{Text: "phial extraction uses Claude Haiku through the Anthropic provider, with max tokens 16384", Subject: "areas/phial", Kind: "fact"},
		},
		judgeErr: errors.New("overloaded"),
	}
	res, err := Session(ctx, f, v, session())
	if err != nil {
		t.Fatal(err)
	}
	if res.Proposed != 1 || res.Judged != 0 {
		t.Fatalf("fallback result = %+v", res)
	}
}

func TestJudgeDropsUnknownTarget(t *testing.T) {
	f := fakeReply(`[{"i":0,"verdict":"same","target":"ph_notnear"},{"i":1,"verdict":"new"},{"i":7,"verdict":"new"},{"i":1,"verdict":"bogus"}]`)
	items := []JudgeItem{{Text: "a", Near: []store.Phial{{ID: "ph_1"}}}, {Text: "b"}}
	got, err := Judge(context.Background(), f, items)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got[0]; ok {
		t.Fatal("a target that is not near was accepted")
	}
	if got[1].Verdict != VerdictNew {
		t.Fatalf("item 1 = %+v", got[1])
	}
}

type fakeReply string

func (f fakeReply) Complete(context.Context, string, string, int) (string, error) {
	return string(f), nil
}

func TestPromptRules(t *testing.T) {
	for _, want := range []string{"A request is the task, not a rule", "An inference is not a fact", "anything pasted or quoted"} {
		if !strings.Contains(system, want) {
			t.Errorf("extraction prompt lacks %q", want)
		}
	}
}

func TestDedupe(t *testing.T) {
	ctx := context.Background()
	v := view(t)
	keep := seed(t, v, "authored", "Run phial-client sync every 5 minutes through launchd on remus")
	drop := seed(t, v, "extracted", "phial-client sync runs every 5 minutes through launchd on remus")
	seed(t, v, "extracted", "The web UI ships a dark theme by default")
	f := &fakeLLM{pairs: map[int]string{0: PairDuplicate}}

	res, err := Dedupe(ctx, f, v, DedupeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Pairs != 1 || res.Duplicates != 1 {
		t.Fatalf("dry run = %+v", res)
	}
	if ps, _ := v.Proposals(ctx, "pending", 10); len(ps) != 0 {
		t.Fatal("a dry run filed proposals")
	}

	if _, err := Dedupe(ctx, f, v, DedupeOptions{Apply: true}); err != nil {
		t.Fatal(err)
	}
	ps, _ := v.Proposals(ctx, "pending", 10)
	if len(ps) != 1 || ps[0].Action != "retract" || ps[0].TargetID != drop.ID || !strings.Contains(ps[0].Reason, keep.ID) {
		t.Fatalf("proposals = %+v", ps)
	}
	if got, _ := v.Get(ctx, drop.ID); got.Status != store.StatusActive {
		t.Fatal("dedupe retracted a phial without review")
	}
	if _, err := v.Resolve(ctx, ps[0].ID, true); err != nil {
		t.Fatal(err)
	}
	if got, _ := v.Get(ctx, drop.ID); got.Status != store.StatusRetracted {
		t.Fatalf("applied retract left status %s", got.Status)
	}
	if got, _ := v.Get(ctx, keep.ID); got.Status != store.StatusActive {
		t.Fatal("the kept phial changed")
	}
}

func TestChoosePrefersRecordedThenLonger(t *testing.T) {
	a := store.Phial{ID: "a", Origin: "extracted", Text: "longer text here"}
	b := store.Phial{ID: "b", Origin: "authored", Text: "short"}
	if keep, _ := choose(pair{a, b}, PairDuplicate); keep.ID != "b" {
		t.Fatal("a recorded phial should win over an extracted one")
	}
	b.Origin = "extracted"
	if keep, _ := choose(pair{a, b}, PairDuplicate); keep.ID != "a" {
		t.Fatal("the longer phial should win")
	}
	if keep, _ := choose(pair{a, b}, PairBContains); keep.ID != "b" {
		t.Fatal("containment decides first")
	}
}

func TestContainedContradictionReachesJudge(t *testing.T) {
	ctx := context.Background()
	v := view(t)
	p := seed(t, v, "authored", "postgres version 15 runs in production; postgres version 16 runs in staging")
	f := &fakeLLM{
		cands:    []Candidate{{Text: "postgres version 16 runs in production", Subject: "areas/phial", Kind: "fact"}},
		verdicts: map[string]string{"postgres": VerdictContradicts},
	}
	res, err := Session(ctx, f, v, session())
	if err != nil {
		t.Fatal(err)
	}
	if res.Conflicts != 1 || res.Confirmed != 0 {
		t.Fatalf("result = %+v; a contradiction made of the phial's words was confirmed", res)
	}
	ps, _ := v.Proposals(ctx, "pending", 10)
	if len(ps) != 1 || ps[0].TargetID != p.ID {
		t.Fatalf("proposals = %+v", ps)
	}
}

func TestJudgeNewCannotLowerWordRule(t *testing.T) {
	ctx := context.Background()
	v := view(t)
	seed(t, v, "extracted", "phial deploys to alastor with docker compose and Traefik")
	f := &fakeLLM{
		cands:    []Candidate{{Text: "phial deploys to remus with docker compose and Traefik", Subject: "areas/phial", Kind: "fact"}},
		verdicts: map[string]string{"remus": VerdictNew},
	}
	res, err := Session(ctx, f, v, session())
	if err != nil {
		t.Fatal(err)
	}
	if res.Proposed != 1 || res.Created != 0 {
		t.Fatalf("result = %+v; a judged-new restatement skipped review", res)
	}
}

type inferenceLLM struct{ fakeLLM }

func (f *inferenceLLM) Complete(ctx context.Context, system, user string, n int) (string, error) {
	if system == judgeSystem {
		return `[{"i":0,"verdict":"new","inference":true}]`, nil
	}
	return f.fakeLLM.Complete(ctx, system, user, n)
}

func TestJudgedInferenceIsDropped(t *testing.T) {
	ctx := context.Background()
	v := view(t)
	seed(t, v, "extracted", "phial CI runs gofmt, vet and race tests on GitHub Actions")
	f := &inferenceLLM{fakeLLM{cands: []Candidate{{Text: "phial has no deploy CI on GitHub Actions", Subject: "areas/phial", Kind: "fact"}}}}
	res, err := Session(ctx, f, v, session())
	if err != nil {
		t.Fatal(err)
	}
	if res.Created != 0 || res.Dropped != 1 {
		t.Fatalf("result = %+v; an inference became a phial", res)
	}
}

func TestTriageLeavesRetractsAndConflicts(t *testing.T) {
	ctx := context.Background()
	v := view(t)
	a := seed(t, v, "authored", "phial deploys to alastor")
	b := seed(t, v, "extracted", "phial is deployed on the alastor VPS")
	if _, err := v.Propose(ctx, store.Proposal{Action: "retract", TargetID: b.ID, Text: "Repeats " + a.ID + ": " + a.Text, Reason: "duplicate of " + a.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Propose(ctx, store.Proposal{TargetID: a.ID, Text: "phial deploys to nymphadora", Reason: "CONFLICT: test"}); err != nil {
		t.Fatal(err)
	}
	logf := func(string, ...any) {}
	res, err := Triage(ctx, v, true, logf)
	if err != nil || res.Skipped != 2 {
		t.Fatalf("Triage = %+v, %v", res, err)
	}
	f := &fakeLLM{verdicts: map[string]string{"phial": VerdictNew}}
	res, err = TriageJudge(ctx, f, v, true, logf)
	if err != nil || res.Skipped != 2 || f.calls["judge"] != 0 {
		t.Fatalf("TriageJudge = %+v, %v, judge calls %d", res, err, f.calls["judge"])
	}
	if ps, _ := v.Proposals(ctx, "pending", 10); len(ps) != 2 {
		t.Fatalf("a triage resolved a retract or a conflict: %d pending", len(ps))
	}
}

func TestTriageJudge(t *testing.T) {
	ctx := context.Background()
	v := view(t)
	a := seed(t, v, "extracted", "phial-client syncs every 5 minutes")
	b := seed(t, v, "extracted", "phial-client keeps tokens in client.toml")
	pa, _ := v.Propose(ctx, store.Proposal{TargetID: a.ID, Text: "phial-client sync runs every five minutes", Reason: "restates"})
	pb, _ := v.Propose(ctx, store.Proposal{TargetID: b.ID, Text: "phial-client keeps OAuth tokens in client.toml under [auth]", Reason: "restates"})
	f := &fakeLLM{verdicts: map[string]string{"five minutes": VerdictSame, "OAuth": VerdictRefines}}
	res, err := TriageJudge(ctx, f, v, true, func(string, ...any) {})
	if err != nil {
		t.Fatal(err)
	}
	if res.Confirmed != 1 || res.Kept != 1 {
		t.Fatalf("result = %+v", res)
	}
	if got, _ := v.Proposals(ctx, "pending", 10); len(got) != 1 || got[0].ID != pb.ID {
		t.Fatalf("pending = %+v, want only %s", got, pb.ID)
	}
	_ = pa
}

func TestDedupeRepeatRunFilesNothingNew(t *testing.T) {
	ctx := context.Background()
	v := view(t)
	seed(t, v, "extracted", "phial-client sync runs every 5 minutes through launchd on remus")
	seed(t, v, "extracted", "Run phial-client sync every 5 minutes through launchd on remus")
	if _, err := Dedupe(ctx, &fakeLLM{pairs: map[int]string{0: PairAContains}}, v, DedupeOptions{Apply: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := Dedupe(ctx, &fakeLLM{pairs: map[int]string{0: PairBContains}}, v, DedupeOptions{Apply: true}); err != nil {
		t.Fatal(err)
	}
	if ps, _ := v.Proposals(ctx, "pending", 10); len(ps) != 1 {
		t.Fatalf("%d pending retracts after two runs, want 1", len(ps))
	}
}

func TestJudgedNewNotConfirmedByOlderPhial(t *testing.T) {
	ctx := context.Background()
	v := view(t)
	p := seed(t, v, "authored", "phial uses Traefik for TLS on alastor")
	f := &fakeLLM{
		cands:    []Candidate{{Text: "phial does not use Traefik on alastor", Subject: "areas/phial", Kind: "fact"}},
		verdicts: map[string]string{"does not": VerdictNew},
	}
	res, err := Session(ctx, f, v, session())
	if err != nil {
		t.Fatal(err)
	}
	if res.Confirmed != 0 || res.Proposed != 1 {
		t.Fatalf("result = %+v; a judged-new candidate confirmed the older phial", res)
	}
	if got, _ := v.Get(ctx, p.ID); got.Status != store.StatusActive || got.Text != p.Text {
		t.Fatal("the authored phial changed")
	}
}

func TestSessionRewordingsFileOnePhial(t *testing.T) {
	ctx := context.Background()
	v := view(t)
	seed(t, v, "extracted", "phial web UI listens behind Traefik")
	f := &fakeLLM{
		cands: []Candidate{
			{Text: "The phial web UI offers a dark theme", Subject: "areas/phial", Kind: "fact"},
			{Text: "phial web UI offers a dark theme", Subject: "areas/phial", Kind: "fact"},
		},
		verdicts: map[string]string{"dark theme": VerdictNew},
	}
	res, err := Session(ctx, f, v, session())
	if err != nil {
		t.Fatal(err)
	}
	if res.Created != 1 || res.Confirmed != 1 {
		t.Fatalf("result = %+v; two rewordings in one session made two phials", res)
	}
}

func TestTriageJudgeKeepsFloorProposal(t *testing.T) {
	ctx := context.Background()
	v := view(t)
	a := seed(t, v, "extracted", "phial deploys to alastor with docker compose and Traefik")
	if _, err := v.Propose(ctx, store.Proposal{TargetID: a.ID, Text: "phial deploys to remus with docker compose and Traefik", Reason: "judged new but restates 80% of the phial"}); err != nil {
		t.Fatal(err)
	}
	f := &fakeLLM{verdicts: map[string]string{"remus": VerdictNew}}
	res, err := TriageJudge(ctx, f, v, true, func(string, ...any) {})
	if err != nil || res.Kept != 1 || res.New != 0 {
		t.Fatalf("TriageJudge = %+v, %v; the floor was lowered", res, err)
	}
}

func TestDedupeAllFailedIsAnError(t *testing.T) {
	ctx := context.Background()
	v := view(t)
	seed(t, v, "extracted", "phial-client sync runs every 5 minutes through launchd on remus")
	seed(t, v, "extracted", "Run phial-client sync every 5 minutes through launchd on remus")
	res, err := Dedupe(ctx, errLLM{}, v, DedupeOptions{})
	if err == nil || res.Failed != 1 {
		t.Fatalf("Dedupe = %+v, %v; want an error when every call failed", res, err)
	}
}

type errLLM struct{}

func (errLLM) Complete(context.Context, string, string, int) (string, error) {
	return "", errors.New("401")
}

func TestDedupeNeverKeepsALongPhial(t *testing.T) {
	ctx := context.Background()
	v := view(t)
	focused := seed(t, v, "extracted", "Traefik on alastor does not watch its config files; run docker restart store-traefik-1 after a change")
	seed(t, v, "imported", "Traefik on alastor does not watch its config files; run docker restart store-traefik-1 after a change. "+strings.Repeat("Other host notes about the deploy and the VMs. ", 40))
	f := &fakeLLM{pairs: map[int]string{0: PairBContains}}
	res, err := Dedupe(ctx, f, v, DedupeOptions{Apply: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Pairs != 0 || res.Duplicates != 0 || res.Long != 1 || f.calls["pairs"] != 0 {
		t.Fatalf("result = %+v, judge calls %d; a long phial was paired", res, f.calls["pairs"])
	}
	if got, _ := v.Get(ctx, focused.ID); got.Status != store.StatusActive {
		t.Fatal("the focused phial was retracted")
	}
}

func TestDedupePairsTwoLongPhials(t *testing.T) {
	ctx := context.Background()
	v := view(t)
	body := strings.Repeat("Host notes about the alastor deploy, Traefik and the VMs. ", 30)
	seed(t, v, "imported", "MentorDb host notes. "+body)
	seed(t, v, "imported", "MentorDb host notes, copy. "+body)
	f := &fakeLLM{pairs: map[int]string{0: PairDuplicate}}
	res, err := Dedupe(ctx, f, v, DedupeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Pairs != 1 || res.Duplicates != 1 || res.Long != 2 {
		t.Fatalf("result = %+v; two long copies were not paired", res)
	}
}
