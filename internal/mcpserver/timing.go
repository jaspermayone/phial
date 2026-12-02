package mcpserver

import (
	"context"
	"log/slog"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jaspermayone/phial/internal/store"
)

// callTimer collects per-call numbers for the tool-call log line.
type callTimer struct {
	store   time.Duration // time spent in timed store calls
	timed   bool          // false when the tool times no store call
	results int           // result count, -1 when the tool has none
}

type timerKey struct{}

func timerFrom(ctx context.Context) *callTimer {
	t, _ := ctx.Value(timerKey{}).(*callTimer)
	return t
}

// timeStore runs f and adds its duration to the call's store time.
func timeStore(ctx context.Context, f func()) {
	t := timerFrom(ctx)
	if t == nil {
		f()
		return
	}
	start := time.Now()
	f()
	t.store += time.Since(start)
	t.timed = true
}

// setResults records how many results the call returned.
func setResults(ctx context.Context, n int) {
	if t := timerFrom(ctx); t != nil {
		t.results = n
	}
}

// logged wraps a tool handler with one Info log line per call:
//
//	tool call tool=recall total_ms=12.3 store_ms=9.8 results=7 error=false
//
// results is -1 for tools that do not count results. store_ms is -1 for tools
// that time no store call (the write tools). It does not change what
// the tool does or returns. The log lines are the input for any decision on
// hot and cold storage.
func logged[A any](name string, fn mcp.ToolHandlerFor[A, any]) mcp.ToolHandlerFor[A, any] {
	return func(ctx context.Context, req *mcp.CallToolRequest, a A) (*mcp.CallToolResult, any, error) {
		t := &callTimer{results: -1}
		start := time.Now()
		res, out, err := fn(context.WithValue(ctx, timerKey{}, t), req, a)
		failed := err != nil || (res != nil && res.IsError)
		slog.Info("tool call",
			"tool", name,
			"total_ms", float64(time.Since(start).Microseconds())/1000,
			"store_ms", storeMS(t),
			"results", t.results,
			"error", failed,
		)
		return res, out, err
	}
}

// recallQ is v.Recall with its time counted as store time.
func (h *handlers) recallQ(ctx context.Context, q store.Query) (rs []store.Result, err error) {
	timeStore(ctx, func() { rs, err = h.v.Recall(ctx, q) })
	return rs, err
}

// receipts is v.RecordReceipts with its time counted as store time.
func (h *handlers) receipts(ctx context.Context, surface string, rs []store.Result) {
	timeStore(ctx, func() { h.v.RecordReceipts(ctx, surface, rs) })
}

// timed runs f and counts its duration as store time.
func timed[T any](ctx context.Context, f func() (T, error)) (v T, err error) {
	timeStore(ctx, func() { v, err = f() })
	return v, err
}

func storeMS(t *callTimer) float64 {
	if !t.timed {
		return -1
	}
	return float64(t.store.Microseconds()) / 1000
}
