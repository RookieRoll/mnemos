package storage

import (
	"context"
	"fmt"

	"github.com/polyxmedia/mnemos/internal/memory"
)

var _ memory.UtilityReader = (*obsStore)(nil)

// UtilityEvidence aggregates existing exposure, selection, detail-read, and
// replacement evidence for the requested observations. It only reads existing
// rows (injections, delivery_events, observations, observation_links); it
// never updates access_count or any other statistic, so shared reads stay
// read-only for the original author.
//
// First version limits feedback to the current caller's own agent_id/project:
// every query filters both labels, and callers never pass shared records here.
func (s *obsStore) UtilityEvidence(ctx context.Context, agentID, project string, ids []string) (map[string]memory.UtilityEvidence, error) {
	out := make(map[string]memory.UtilityEvidence, len(ids))
	if len(ids) == 0 || agentID == "" {
		return out, nil
	}
	requested := make(map[string]bool, len(ids))
	unique := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != "" && !requested[id] {
			requested[id] = true
			unique = append(unique, id)
		}
	}
	if len(unique) == 0 {
		return out, nil
	}
	ph := placeholders(len(unique))
	idArgs := stringSliceAny(unique)
	// Only records owned by the authorized caller/project may produce utility
	// evidence; shared records stay neutral and are never aggregated here.
	ownArgs := append(append([]any{}, idArgs...), agentID, project)
	ownRows, err := s.db.QueryContext(ctx, `SELECT id FROM observations
		WHERE id IN (`+ph+`) AND scope = 'project' AND agent_id = ? AND COALESCE(project, '') = ?`, ownArgs...)
	if err != nil {
		return nil, fmt.Errorf("storage: read utility owners: %w", err)
	}
	var owned []string
	for ownRows.Next() {
		var id string
		if err := ownRows.Scan(&id); err != nil {
			_ = ownRows.Close()
			return nil, fmt.Errorf("storage: scan utility owner: %w", err)
		}
		owned = append(owned, id)
	}
	if err := ownRows.Err(); err != nil {
		_ = ownRows.Close()
		return nil, fmt.Errorf("storage: iterate utility owners: %w", err)
	}
	if err := ownRows.Close(); err != nil {
		return nil, err
	}
	if len(owned) == 0 {
		return out, nil
	}
	for _, id := range owned {
		out[id] = memory.UtilityEvidence{}
	}
	ph = placeholders(len(owned))
	idArgs = stringSliceAny(owned)

	// Exposures: one row per surfacing into context, restricted to the
	// authorized caller and project.
	expArgs := make([]any, 0, len(owned)+3)
	expArgs = append(expArgs, "observation", agentID, project)
	expArgs = append(expArgs, idArgs...)
	rows, err := s.db.QueryContext(ctx, `SELECT ref_id, COUNT(*) FROM injections
		WHERE kind = ? AND agent_id = ? AND COALESCE(project, '') = ? AND ref_id IN (`+ph+`)
		GROUP BY ref_id`, expArgs...)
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

	// Selections: aggregate on the database side, filtered by author, project
	// and candidate IDs. SELECT DISTINCT (event_id, value) counts each ID at
	// most once per delivery event. SQLite guards malformed/non-array text in
	// unrelated historical rows via json_valid/json_type; PostgreSQL guards
	// non-array JSONB scalars via jsonb_typeof.
	selArgs := make([]any, 0, len(owned)+2)
	selArgs = append(selArgs, agentID, project)
	selArgs = append(selArgs, idArgs...)
	var selQuery string
	if s.db.isPostgres() {
		selQuery = `SELECT val, COUNT(*) FROM (
			SELECT DISTINCT e.id AS event_id, je.value AS val
			  FROM delivery_events e
			  CROSS JOIN LATERAL jsonb_array_elements_text(
			    CASE WHEN jsonb_typeof(e.selected_ids) = 'array' THEN e.selected_ids ELSE '[]'::jsonb END
			  ) AS je(value)
			 WHERE e.agent_id = ? AND COALESCE(e.project, '') = ? AND je.value IN (` + ph + `)
		) t GROUP BY val`
	} else {
		selQuery = `SELECT val, COUNT(*) FROM (
			SELECT DISTINCT e.id AS event_id, CAST(je.value AS TEXT) AS val
			  FROM delivery_events e
			  JOIN json_each(CASE
			    WHEN json_valid(e.selected_ids) THEN
			      CASE WHEN json_type(e.selected_ids) = 'array' THEN e.selected_ids ELSE '[]' END
			    ELSE '[]'
			  END) je
			 WHERE e.agent_id = ? AND COALESCE(e.project, '') = ? AND CAST(je.value AS TEXT) IN (` + ph + `)
		) t GROUP BY val`
	}
	selRows, err := s.db.QueryContext(ctx, selQuery, selArgs...)
	if err != nil {
		return nil, fmt.Errorf("storage: read utility selections: %w", err)
	}
	for selRows.Next() {
		var id string
		var n int
		if err := selRows.Scan(&id, &n); err != nil {
			_ = selRows.Close()
			return nil, fmt.Errorf("storage: scan utility selection: %w", err)
		}
		if e, ok := out[id]; ok {
			e.Selections = n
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
	accArgs := make([]any, 0, len(owned)+2)
	accArgs = append(accArgs, idArgs...)
	accArgs = append(accArgs, agentID, project)
	accRows, err := s.db.QueryContext(ctx, `SELECT id, access_count FROM observations
		WHERE id IN (`+ph+`) AND agent_id = ? AND COALESCE(project, '') = ?`, accArgs...)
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
	linkRows, err := s.db.QueryContext(ctx, `SELECT DISTINCT target_id FROM observation_links WHERE link_type = 'supersedes' AND target_id IN (`+ph+`)`, idArgs...)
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
