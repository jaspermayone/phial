package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/jaspermayone/phial/internal/store"
)

func statsCmd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("stats", flag.ContinueOnError)
	days := fs.Int("days", 30, "window for use, extraction and ledger counts, in days")
	top := fs.Int("top", 15, "how many rows to show in ranked lists")
	asJSON := fs.Bool("json", false, "print the report as JSON")
	user := userFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *top < 1 {
		return errors.New("--top must be 1 or more")
	}
	if *days < 1 {
		return errors.New("--days must be 1 or more")
	}
	cfg, m, err := manager()
	if err != nil {
		return err
	}
	defer m.Close()
	v, err := viewFor(cfg, m, *user)
	if err != nil {
		return err
	}
	u, err := v.Own.Usage(ctx, v.Own.Now().AddDate(0, 0, -*days), *top)
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(u)
	}
	printUsage(os.Stdout, u, *days)
	return nil
}

func pct(n, of int) string {
	if of == 0 {
		return "n/a"
	}
	return fmt.Sprintf("%.0f%%", 100*float64(n)/float64(of))
}

func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func printCounts(w io.Writer, title string, cs []store.Count) {
	fmt.Fprintf(w, "%s:", title)
	if len(cs) == 0 {
		fmt.Fprintln(w, " none")
		return
	}
	for _, c := range cs {
		k := c.Key
		if k == "" {
			k = "(none)"
		}
		fmt.Fprintf(w, "  %s=%d", k, c.Count)
	}
	fmt.Fprintln(w)
}

func printUsage(out io.Writer, u *store.Usage, days int) {
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintf(out, "Window: last %d days (since %s). Own store only; pools are not included.\n", days, u.Since.Format("2006-01-02 15:04 MST"))

	fmt.Fprintln(out, "\n== Store ==")
	fmt.Fprintf(out, "active=%d  superseded=%d  retracted=%d\n", u.Store.Active, u.Store.Superseded, u.Store.Retracted)
	printCounts(out, "active by origin", u.Store.ActiveOrigin)
	printCounts(out, "active by created_by", u.Store.ActiveAuthor)
	printCounts(out, "active by kind", u.Store.ActiveKind)
	fmt.Fprintln(out, "top subjects by active phials:")
	for _, c := range u.Store.TopSubjects {
		fmt.Fprintf(tw, "  %d\t%s\n", c.Count, c.Key)
	}
	tw.Flush()

	fmt.Fprintln(out, "\n== Use ==")
	fmt.Fprintf(out, "serves in window: %d\n", u.Serve.Total)
	printCounts(out, "by surface", u.Serve.BySurface)
	fmt.Fprintln(out, "most served phials:")
	fmt.Fprintln(tw, "  COUNT\tLAST SERVED\tID\tSUBJECT\tTEXT")
	for _, s := range u.Serve.Top {
		fmt.Fprintf(tw, "  %d\t%s\t%s\t%s\t%s\n", s.Count, s.LastServed.Format("2006-01-02"), s.ID, s.Subject, clip(s.Text, 70))
	}
	tw.Flush()
	fmt.Fprintln(out, "active phials served at least once in the window, by origin:")
	for _, o := range u.Serve.ServedByOrigin {
		fmt.Fprintf(tw, "  %s\t%d of %d\t%s\n", o.Origin, o.Served, o.Active, pct(o.Served, o.Active))
	}
	tw.Flush()
	fmt.Fprintf(out, "active phials never served (all time): %d (%s of active)\n", u.Serve.NeverServed, pct(u.Serve.NeverServed, u.Store.Active))
	for _, c := range u.Serve.NeverSubjects {
		fmt.Fprintf(tw, "  %d\t%s\n", c.Count, c.Key)
	}
	tw.Flush()

	fmt.Fprintln(out, "\n== Extraction ==")
	fmt.Fprintln(tw, "SOURCE\tUPLOADED\tEXTRACTED\tFAILED\tPENDING")
	for _, x := range u.Extraction.Sessions {
		fmt.Fprintf(tw, "%s\t%d\t%d\t%d\t%d\n", x.Source, x.Uploaded, x.Extracted, x.Failed, x.Pending)
	}
	tw.Flush()
	printCounts(out, "ledger, actor extract", u.Extraction.Ledger)

	fmt.Fprintln(out, "\n== Review (all time) ==")
	printCounts(out, "proposals by state", u.Review.ByState)
	fmt.Fprintf(out, "apply rate: %d applied of %d resolved (%s)\n", u.Review.Applied, u.Review.Resolved, pct(u.Review.Applied, u.Review.Resolved))
	if u.Review.OldestPending != nil {
		fmt.Fprintf(out, "oldest pending proposal: %.1f days old\n", u.Review.OldestAgeHours/24)
	} else {
		fmt.Fprintln(out, "oldest pending proposal: none")
	}
	fmt.Fprintln(out, "pending by subject:")
	for _, c := range u.Review.PendingBy {
		fmt.Fprintf(tw, "  %d\t%s\n", c.Count, c.Key)
	}
	tw.Flush()

	fmt.Fprintln(out, "\n== Ledger activity in window ==")
	fmt.Fprintln(tw, "ACTOR\tACTION\tCOUNT")
	for _, l := range u.Ledger {
		actor := l.Actor
		if actor == "" {
			actor = "(none)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%d\n", actor, l.Action, l.Count)
	}
	tw.Flush()
}
