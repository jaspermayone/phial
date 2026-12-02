package store

import (
	"context"
	"time"
)

// Count is one labelled number in a usage report.
type Count struct {
	Key   string `json:"key"`
	Count int    `json:"count"`
}

// Served is one phial and how often receipts say it was served.
type Served struct {
	ID         string    `json:"id"`
	Subject    string    `json:"subject"`
	Text       string    `json:"text"`
	Count      int       `json:"count"`
	LastServed time.Time `json:"last_served"`
}

// OriginUse shows how many active phials of one origin were served in the window.
type OriginUse struct {
	Origin string `json:"origin"`
	Active int    `json:"active"`
	Served int    `json:"served"`
}

// SourceExtraction counts the sessions of one source in the window.
type SourceExtraction struct {
	Source    string `json:"source"`
	Uploaded  int    `json:"uploaded"`
	Extracted int    `json:"extracted"`
	Failed    int    `json:"failed"`
	Pending   int    `json:"pending"`
}

// LedgerCount is the ledger count for one actor and action.
type LedgerCount struct {
	Actor  string `json:"actor"`
	Action string `json:"action"`
	Count  int    `json:"count"`
}

// StoreUsage describes what the store holds.
type StoreUsage struct {
	Active       int     `json:"active"`
	Superseded   int     `json:"superseded"`
	Retracted    int     `json:"retracted"`
	ActiveOrigin []Count `json:"active_by_origin"`
	ActiveAuthor []Count `json:"active_by_created_by"`
	ActiveKind   []Count `json:"active_by_kind"`
	TopSubjects  []Count `json:"top_subjects"`
}

// ServeUsage describes receipts in the window.
type ServeUsage struct {
	Total          int         `json:"total"`
	BySurface      []Count     `json:"by_surface"`
	Top            []Served    `json:"top"`
	ServedByOrigin []OriginUse `json:"served_by_origin"`
	NeverServed    int         `json:"never_served"`
	NeverSubjects  []Count     `json:"never_served_top_subjects"`
}

// ExtractionUsage describes uploaded sessions and the extract actor.
type ExtractionUsage struct {
	Sessions []SourceExtraction `json:"sessions"`
	Ledger   []Count            `json:"ledger"` // key is the action
}

// ReviewUsage describes the proposal queue.
type ReviewUsage struct {
	ByState        []Count    `json:"by_state"`
	PendingBy      []Count    `json:"pending_by_subject"`
	Applied        int        `json:"applied"`
	Resolved       int        `json:"resolved"`
	ApplyRate      float64    `json:"apply_rate"`
	OldestPending  *time.Time `json:"oldest_pending,omitempty"`
	OldestAgeHours float64    `json:"oldest_pending_age_hours"`
}

// Usage is the report that phial stats prints.
type Usage struct {
	Since      time.Time       `json:"since"`
	Until      time.Time       `json:"until"`
	Store      StoreUsage      `json:"store"`
	Serve      ServeUsage      `json:"serve"`
	Extraction ExtractionUsage `json:"extraction"`
	Review     ReviewUsage     `json:"review"`
	Ledger     []LedgerCount   `json:"ledger"`
}

// Usage builds the usage report. It only reads: receipts never change
// ranking (design 7.1 rule 3). since starts the window and top limits the
// ranked lists. Store counts, the never-served count and the review counts cover
// all time.
func (s *Store) Usage(ctx context.Context, since time.Time, top int) (*Usage, error) {
	if top <= 0 {
		top = 15
	}
	now := s.Now()
	u := &Usage{Since: since, Until: now}
	u.Serve.Top = []Served{}
	u.Serve.ServedByOrigin = []OriginUse{}
	u.Extraction.Sessions = []SourceExtraction{}
	u.Ledger = []LedgerCount{}
	// A bound without the zone suffix sorts at or before every stored time in that
	// second, whatever the fraction digits, so the window includes its first second.
	sinceS := since.UTC().Format("2006-01-02T15:04:05")

	counts := func(q string, args ...any) ([]Count, error) {
		rows, err := s.db.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := []Count{}
		for rows.Next() {
			var c Count
			if err := rows.Scan(&c.Key, &c.Count); err != nil {
				return nil, err
			}
			out = append(out, c)
		}
		return out, rows.Err()
	}

	// Store.
	st := &u.Store
	scs, err := counts(`SELECT status, COUNT(*) FROM phials GROUP BY status`)
	if err != nil {
		return nil, err
	}
	for _, c := range scs {
		switch c.Key {
		case "active":
			st.Active = c.Count
		case "superseded":
			st.Superseded = c.Count
		case "retracted":
			st.Retracted = c.Count
		}
	}
	if st.ActiveOrigin, err = counts(`SELECT origin, COUNT(*) FROM phials WHERE status='active' GROUP BY origin ORDER BY 2 DESC, 1`); err != nil {
		return nil, err
	}
	if st.ActiveAuthor, err = counts(`SELECT created_by, COUNT(*) FROM phials WHERE status='active' GROUP BY created_by ORDER BY 2 DESC, 1`); err != nil {
		return nil, err
	}
	if st.ActiveKind, err = counts(`SELECT kind, COUNT(*) FROM phials WHERE status='active' GROUP BY kind ORDER BY 2 DESC, 1`); err != nil {
		return nil, err
	}
	if st.TopSubjects, err = counts(`SELECT subject, COUNT(*) FROM phials WHERE status='active' GROUP BY subject ORDER BY 2 DESC, 1 LIMIT ?`, top); err != nil {
		return nil, err
	}

	// Use.
	sv := &u.Serve
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM receipts WHERE at >= ?`, sinceS).Scan(&sv.Total); err != nil {
		return nil, err
	}
	if sv.BySurface, err = counts(`SELECT surface, COUNT(*) FROM receipts WHERE at >= ? GROUP BY surface ORDER BY 2 DESC, 1`, sinceS); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT p.id, p.subject, p.text, COUNT(*) AS n, MAX(r.at)
		FROM receipts r JOIN phials p ON p.id = r.phial_id
		WHERE r.at >= ? GROUP BY p.id ORDER BY n DESC, MAX(r.at) DESC, p.id LIMIT ?`, sinceS, top)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var x Served
		var last string
		if err := rows.Scan(&x.ID, &x.Subject, &x.Text, &x.Count, &last); err != nil {
			rows.Close()
			return nil, err
		}
		x.LastServed = parseTS(last)
		sv.Top = append(sv.Top, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	orows, err := s.db.QueryContext(ctx, `SELECT p.origin, COUNT(*),
			COUNT(CASE WHEN EXISTS (SELECT 1 FROM receipts r WHERE r.phial_id = p.id AND r.at >= ?) THEN 1 END)
		FROM phials p WHERE p.status='active' GROUP BY p.origin ORDER BY 2 DESC, 1`, sinceS)
	if err != nil {
		return nil, err
	}
	for orows.Next() {
		var o OriginUse
		if err := orows.Scan(&o.Origin, &o.Active, &o.Served); err != nil {
			orows.Close()
			return nil, err
		}
		sv.ServedByOrigin = append(sv.ServedByOrigin, o)
	}
	orows.Close()
	if err := orows.Err(); err != nil {
		return nil, err
	}
	const never = `FROM phials p WHERE p.status='active' AND NOT EXISTS (SELECT 1 FROM receipts r WHERE r.phial_id = p.id)`
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) `+never).Scan(&sv.NeverServed); err != nil {
		return nil, err
	}
	if sv.NeverSubjects, err = counts(`SELECT p.subject, COUNT(*) `+never+` GROUP BY p.subject ORDER BY 2 DESC, 1 LIMIT ?`, top); err != nil {
		return nil, err
	}

	// Extraction.
	srows, err := s.db.QueryContext(ctx, `SELECT source, COUNT(*),
			COALESCE(SUM(extracted_at != '' AND extract_error = ''), 0),
			COALESCE(SUM(extracted_at != '' AND extract_error != ''), 0),
			COALESCE(SUM(extracted_at = ''), 0)
		FROM sessions WHERE uploaded_at >= ? GROUP BY source ORDER BY 2 DESC, 1`, sinceS)
	if err != nil {
		return nil, err
	}
	for srows.Next() {
		var x SourceExtraction
		if err := srows.Scan(&x.Source, &x.Uploaded, &x.Extracted, &x.Failed, &x.Pending); err != nil {
			srows.Close()
			return nil, err
		}
		u.Extraction.Sessions = append(u.Extraction.Sessions, x)
	}
	srows.Close()
	if err := srows.Err(); err != nil {
		return nil, err
	}
	if u.Extraction.Ledger, err = counts(`SELECT action, COUNT(*) FROM ledger WHERE actor='extract' AND at >= ? GROUP BY action ORDER BY 2 DESC, 1`, sinceS); err != nil {
		return nil, err
	}

	// Review.
	rv := &u.Review
	if rv.ByState, err = counts(`SELECT state, COUNT(*) FROM proposals GROUP BY state ORDER BY 2 DESC, 1`); err != nil {
		return nil, err
	}
	for _, c := range rv.ByState {
		switch c.Key {
		case "applied":
			rv.Applied = c.Count
			rv.Resolved += c.Count
		case "rejected":
			rv.Resolved += c.Count
		}
	}
	if rv.Resolved > 0 {
		rv.ApplyRate = float64(rv.Applied) / float64(rv.Resolved)
	}
	if rv.PendingBy, err = counts(`SELECT subject, COUNT(*) FROM proposals WHERE state='pending' GROUP BY subject ORDER BY 2 DESC, 1 LIMIT ?`, top); err != nil {
		return nil, err
	}
	var oldest string
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MIN(created_at), '') FROM proposals WHERE state='pending'`).Scan(&oldest); err != nil {
		return nil, err
	}
	if t := parseTS(oldest); !t.IsZero() {
		rv.OldestPending = &t
		rv.OldestAgeHours = now.Sub(t).Hours()
	}

	// Ledger.
	lrows, err := s.db.QueryContext(ctx, `SELECT actor, action, COUNT(*) FROM ledger WHERE at >= ? GROUP BY actor, action ORDER BY 3 DESC, 1, 2`, sinceS)
	if err != nil {
		return nil, err
	}
	defer lrows.Close()
	for lrows.Next() {
		var c LedgerCount
		if err := lrows.Scan(&c.Actor, &c.Action, &c.Count); err != nil {
			return nil, err
		}
		u.Ledger = append(u.Ledger, c)
	}
	return u, lrows.Err()
}
