package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/polyxmedia/mnemos/internal/experiment"
)

// ExperimentSampleData reads only opted-in, unexpired prompt inputs from one
// policy window. It never changes the raw-input retention policy.
func (d *DB) ExperimentSampleData(ctx context.Context, version string, start, now time.Time) ([]experiment.Event, map[string]experiment.MemoryText, error) {
	rows, err := d.sql.QueryContext(ctx, `SELECT e.id,e.channel,COALESCE(e.project,''),i.content,e.candidate_ids,e.displayed_ids
		FROM delivery_events e JOIN experiment_inputs i ON i.event_id=e.id
		WHERE e.policy_version=? AND e.created_at>=? AND i.expires_at>? AND i.input_kind='prompt'
		AND e.arm IN ('push','index') ORDER BY e.created_at,e.id`, version, start.UTC(), now.UTC())
	if err != nil {
		return nil, nil, fmt.Errorf("storage: query experiment samples: %w", err)
	}
	defer rows.Close()
	var events []experiment.Event
	ids := map[string]bool{}
	for rows.Next() {
		var e experiment.Event
		var candidates, displayed string
		if err := rows.Scan(&e.ID, &e.Channel, &e.Project, &e.Query, &candidates, &displayed); err != nil {
			return nil, nil, fmt.Errorf("storage: scan experiment sample: %w", err)
		}
		var candidateIDs []string
		if err := json.Unmarshal([]byte(candidates), &candidateIDs); err != nil {
			return nil, nil, fmt.Errorf("storage: decode experiment candidates: %w", err)
		}
		if err := json.Unmarshal([]byte(displayed), &e.Injected); err != nil {
			return nil, nil, fmt.Errorf("storage: decode experiment displayed IDs: %w", err)
		}
		for _, id := range candidateIDs {
			e.Candidates = append(e.Candidates, experiment.Scored{ID: id})
			ids[id] = true
		}
		for _, id := range e.Injected {
			ids[id] = true
		}
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("storage: iterate experiment samples: %w", err)
	}
	texts := make(map[string]experiment.MemoryText, len(ids))
	for id := range ids {
		var item experiment.MemoryText
		err := d.sql.QueryRowContext(ctx, `SELECT title,content,COALESCE(project,'') FROM observations WHERE id=? AND scope='project'`, id).Scan(&item.Title, &item.Content, &item.Project)
		if err == nil {
			texts[id] = item
		}
	}
	return events, texts, nil
}
