package storage

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/polyxmedia/mnemos/internal/memory"
)

var _ memory.UtilityReader = (*obsStore)(nil)

// UtilityEvidence aggregates existing exposure, selection, detail-read, and
// replacement evidence for the requested observations. It only reads existing
// rows (injections, delivery_events, observations, observation_links); it
// never updates access_count or any other statistic, so shared reads stay
// read-only for the original author.
func (s *obsStore) UtilityEvidence(ctx context.Context, ids []string) (map[string]memory.UtilityEvidence, error) {
	out := make(map[string]memory.UtilityEvidence, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	requested := make(map[string]bool, len(ids))
	unique := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != "" && !requested[id] {
			requested[id] = true
			unique = append(unique, id)
			out[id] = memory.UtilityEvidence{}
		}
	}
	if len(unique) == 0 {
		return out, nil
	}
	ph := placeholders(len(unique))
	args := make([]any, 0, len(unique)+1)
	args = append(args, "observation")
	for _, id := range unique {
		args = append(args, id)
	}

	// Exposures: one row per surfacing into context.
	rows, err := s.db.QueryContext(ctx, `SELECT ref_id, COUNT(*) FROM injections WHERE kind = ? AND ref_id IN (`+ph+`) GROUP BY ref_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("storage: read utility exposures: %w", err)
	}
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("storage: scan utility exposure: %w", err)
		}
		if e, ok := out[id]; ok {
			e.Exposures = n
			out[id] = e
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("storage: iterate utility exposures: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	// Selections: existing delivery decisions whose selected_ids list includes
	// the observation. selected_ids is a JSON array in both SQLite and PG.
	selRows, err := s.db.QueryContext(ctx, `SELECT CAST(selected_ids AS TEXT) FROM delivery_events WHERE selected_ids IS NOT NULL`)
	if err != nil {
		return nil, fmt.Errorf("storage: read utility selections: %w", err)
	}
	for selRows.Next() {
		var raw string
		if err := selRows.Scan(&raw); err != nil {
			_ = selRows.Close()
			return nil, fmt.Errorf("storage: scan utility selection: %w", err)
		}
		var selected []string
		if err := json.Unmarshal([]byte(raw), &selected); err != nil {
			_ = selRows.Close()
			return nil, fmt.Errorf("storage: decode delivery selected ids: %w", err)
		}
		seen := make(map[string]bool, len(selected))
		for _, id := range selected {
			if !requested[id] || seen[id] {
				continue
			}
			seen[id] = true
			e := out[id]
			e.Selections++
			out[id] = e
		}
	}
	if err := selRows.Err(); err != nil {
		_ = selRows.Close()
		return nil, fmt.Errorf("storage: iterate utility selections: %w", err)
	}
	if err := selRows.Close(); err != nil {
		return nil, err
	}

	// Detail reads: verify/calibrate.go compatibility proxy, access_count
	// beyond the surfacing log. Only used to avoid a false unused penalty;
	// never written back and never turned into a second access bonus.
	accRows, err := s.db.QueryContext(ctx, `SELECT id, access_count FROM observations WHERE id IN (`+ph+`)`, stringSliceAny(unique)...)
	if err != nil {
		return nil, fmt.Errorf("storage: read utility detail reads: %w", err)
	}
	for accRows.Next() {
		var id string
		var access int
		if err := accRows.Scan(&id, &access); err != nil {
			_ = accRows.Close()
			return nil, fmt.Errorf("storage: scan utility detail reads: %w", err)
		}
		if e, ok := out[id]; ok {
			if extra := access - e.Exposures; extra > 0 {
				e.DetailReads = extra
				out[id] = e
			}
		}
	}
	if err := accRows.Err(); err != nil {
		_ = accRows.Close()
		return nil, fmt.Errorf("storage: iterate utility detail reads: %w", err)
	}
	if err := accRows.Close(); err != nil {
		return nil, err
	}

	// Normal version replacement is neutral, not negative feedback.
	linkRows, err := s.db.QueryContext(ctx, `SELECT DISTINCT target_id FROM observation_links WHERE link_type = 'supersedes' AND target_id IN (`+ph+`)`, stringSliceAny(unique)...)
	if err != nil {
		return nil, fmt.Errorf("storage: read utility replacements: %w", err)
	}
	for linkRows.Next() {
		var id string
		if err := linkRows.Scan(&id); err != nil {
			_ = linkRows.Close()
			return nil, fmt.Errorf("storage: scan utility replacement: %w", err)
		}
		if e, ok := out[id]; ok {
			e.Superseded = true
			out[id] = e
		}
	}
	if err := linkRows.Err(); err != nil {
		_ = linkRows.Close()
		return nil, fmt.Errorf("storage: iterate utility replacements: %w", err)
	}
	if err := linkRows.Close(); err != nil {
		return nil, err
	}
	return out, nil
}

func stringSliceAny(ids []string) []any {
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = id
	}
	return out
}
