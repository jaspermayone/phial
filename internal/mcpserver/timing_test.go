package mcpserver

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func TestToolCallLogLine(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	cs, _ := connect(t)
	call(t, cs, "remember", map[string]any{"subject": "topics/x", "kind": "fact", "text": "timing probe"})
	call(t, cs, "recall", map[string]any{"query": "probe"})
	call(t, cs, "confirm", map[string]any{"id": "ph_000000000000000000000000"})

	lines := map[string]string{}
	for _, l := range strings.Split(buf.String(), "\n") {
		if strings.Contains(l, `msg="tool call"`) {
			for _, name := range []string{"remember", "recall", "confirm"} {
				if strings.Contains(l, "tool="+name+" ") {
					lines[name] = l
				}
			}
		}
	}
	// A write tool times no store call and counts no results.
	if l := lines["remember"]; !strings.Contains(l, "store_ms=-1") || !strings.Contains(l, "results=-1") || !strings.Contains(l, "error=false") {
		t.Errorf("remember line: %q", l)
	}
	// A read tool counts its results and times the store.
	if l := lines["recall"]; !strings.Contains(l, "results=1") || strings.Contains(l, "store_ms=-1") {
		t.Errorf("recall line: %q", l)
	}
	// A failed call logs error=true.
	if l := lines["confirm"]; !strings.Contains(l, "error=true") {
		t.Errorf("confirm line: %q", l)
	}
}
