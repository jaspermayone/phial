package mcpserver

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jaspermayone/phial/internal/store"
)

func TestPoolProposalsAreCapped(t *testing.T) {
	ctx := context.Background()
	cs, v, _ := connectAt(t, "2026-07-28", nil)
	p, _, err := v.Remember(ctx, store.RememberInput{Subject: "areas/crane", Text: "Builds with cargo", Actor: "ana"})
	if err != nil {
		t.Fatal(err)
	}
	for i := range store.MaxPendingMCP {
		if out, isErr := call(t, cs, "retract", map[string]any{"id": p.ID, "reason": fmt.Sprintf("reason %d", i)}); isErr {
			t.Fatalf("retract %d: %s", i, out)
		}
	}
	out, isErr := call(t, cs, "retract", map[string]any{"id": p.ID, "reason": "one more"})
	if !isErr || !strings.Contains(out, "pending proposals") {
		t.Fatalf("over the cap: %s", out)
	}
	ps, err := v.Proposals(ctx, "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != store.MaxPendingMCP || ps[0].Source != store.SourceMCP {
		t.Fatalf("%d proposals, source %q", len(ps), ps[0].Source)
	}
}

func TestPoolSupersedeShowsKindAndPathChanges(t *testing.T) {
	ctx := context.Background()
	cs, v, _ := connectAt(t, "2026-07-28", nil)
	p, _, err := v.Remember(ctx, store.RememberInput{Subject: "areas/crane", Text: "Builds with cargo", Paths: []string{"build"}})
	if err != nil {
		t.Fatal(err)
	}
	out, isErr := call(t, cs, "supersede", map[string]any{"id": p.ID, "text": "Builds with bazel", "kind": "decision", "paths": []string{"build.tool"}})
	if isErr || !strings.Contains(out, "kind: fact -> decision") || !strings.Contains(out, "paths: build -> build.tool") {
		t.Fatalf("supersede: %s", out)
	}
	if out, isErr := call(t, cs, "supersede", map[string]any{"id": p.ID, "text": "Builds with make", "kind": "rumour"}); !isErr || !strings.Contains(out, "kind") {
		t.Fatalf("bad kind: %s", out)
	}
}
