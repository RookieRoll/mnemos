package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/polyxmedia/mnemos/internal/delivery"
)

// Deliveries returns the decision-event store backed by this database.
func (d *DB) Deliveries() delivery.Store { return &deliveryStore{db: d.sql} }

type deliveryStore struct{ db *sql.DB }

func (s *deliveryStore) RecordDecision(ctx context.Context, event delivery.Decision) error {
	candidates, err := json.Marshal(event.CandidateIDs)
	if err != nil {
		return fmt.Errorf("storage: encode candidate IDs: %w", err)
	}
	selected, err := json.Marshal(event.SelectedIDs)
	if err != nil {
		return fmt.Errorf("storage: encode selected IDs: %w", err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("storage: begin delivery decision: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM experiment_inputs WHERE expires_at<=?`, event.CreatedAt.UTC()); err != nil {
		return fmt.Errorf("storage: prune expired inputs: %w", err)
	}
	// The command-hook protocol has no receipt callback. A rendered or written
	// hook response is not evidence that the host accepted it, so production
	// decisions stay unconfirmed until a trusted host-receipt API exists.
	_, err = tx.ExecContext(ctx, `INSERT INTO delivery_events
		(id,created_at,channel,host_session_id,session_id,agent_id,project,arm,policy_version,candidate_count,candidate_ids,displayed_ids,host_confirmed,chars,selected_ids)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,0,?,?)`, event.ID, event.CreatedAt.UTC(), event.Channel,
		nullableStr(event.HostSessionID), nullableStr(event.SessionID), event.AgentID,
		nullableStr(event.Project), nullableStr(event.Arm), event.PolicyVersion,
		len(event.CandidateIDs), string(candidates), "[]", event.Chars, string(selected))
	if err != nil {
		return fmt.Errorf("storage: record delivery decision: %w", err)
	}
	if event.Input != nil {
		if _, err := tx.ExecContext(ctx, `INSERT INTO experiment_inputs(event_id,input_kind,content,expires_at) VALUES(?,?,?,?)`, event.ID, event.Input.Kind, event.Input.Content, event.Input.ExpiresAt.UTC()); err != nil {
			return fmt.Errorf("storage: record opted-in input: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("storage: commit delivery decision: %w", err)
	}
	return nil
}

// PruneExperimentInputs removes expired raw inputs without deleting ordinary
// delivery statistics. The same cleanup also runs on each decision write.
func (d *DB) PruneExperimentInputs(ctx context.Context, at time.Time) (int64, error) {
	result, err := d.sql.ExecContext(ctx, `DELETE FROM experiment_inputs WHERE expires_at<=?`, at.UTC())
	if err != nil {
		return 0, fmt.Errorf("storage: prune experiment inputs: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("storage: count pruned experiment inputs: %w", err)
	}
	return n, nil
}
