package storage

import (
	"context"
	"fmt"
	"time"

	"github.com/polyxmedia/mnemos/internal/memory"
)

// ListTitleIndex returns live, curated titles in the current agent's
// project and global scope, with pinned entries before ordinary entries.
func (s *obsStore) ListTitleIndex(ctx context.Context, agentID, project string, limit int) ([]memory.Observation, error) {
	if agentID == "" {
		agentID = "default"
	}
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	now := time.Now().UTC()
	rows, err := s.db.QueryContext(ctx, s.db.selectObsSQL()+`
		WHERE agent_id=? AND COALESCE(project,'') IN ('',?)
		  AND trust_tier!='raw' AND valid_from <= ? AND `+liveObsSQL("")+`
		ORDER BY pinned DESC, CASE WHEN project=? THEN 0 ELSE 1 END,
		         importance DESC, created_at DESC, id ASC LIMIT ?`, agentID, project, now, now, now, project, limit)
	if err != nil {
		return nil, fmt.Errorf("storage: list title index: %w", err)
	}
	defer rows.Close()
	return scanObsList(rows)
}
