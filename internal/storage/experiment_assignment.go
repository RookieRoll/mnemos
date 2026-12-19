package storage

import (
	"context"
	"fmt"

	"github.com/polyxmedia/mnemos/internal/experiment"
)

// Experiments returns the persistent versioned assignment store.
func (d *DB) Experiments() experiment.AssignmentStore { return &experimentStore{db: d} }

type experimentStore struct{ db *DB }

func (s *experimentStore) Assign(ctx context.Context, a experiment.Assignment) (string, error) {
	tx, err := s.db.sql.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("storage: begin experiment assignment: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, s.db.sql.insertIgnoreSQL(`INSERT OR IGNORE INTO experiment_assignments(harness_kind,host_session_id,experiment_version,arm,assigned_at) VALUES(?,?,?,?,?)`), a.HarnessKind, a.HostSessionID, a.Version, a.Arm, a.AssignedAt.UTC()); err != nil {
		return "", fmt.Errorf("storage: insert experiment assignment: %w", err)
	}
	var arm string
	if err := tx.QueryRowContext(ctx, `SELECT arm FROM experiment_assignments WHERE harness_kind=? AND host_session_id=? AND experiment_version=?`, a.HarnessKind, a.HostSessionID, a.Version).Scan(&arm); err != nil {
		return "", fmt.Errorf("storage: read experiment assignment: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("storage: commit experiment assignment: %w", err)
	}
	return arm, nil
}
