package storage

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/polyxmedia/mnemos/internal/memory"
)

// conflictHintLimit bounds the advisory candidates returned by one save.
const conflictHintLimit = 5

// listConflictHintsTx returns live candidates in the same (project, topic_key)
// group, or same-title candidates when no topic_key was supplied, ordered
// same-author first. Cross-author candidates are included only when the
// context permits same-project shared reads and only for shareable formal
// knowledge; hints never mutate or invalidate any record.
func listConflictHintsTx(ctx context.Context, tx *sql.Tx, d *dbHandle, o *memory.Observation, now time.Time) ([]memory.ConflictHint, error) {
	if o == nil || o.Project == "" {
		return nil, nil
	}
	byTitle := o.TopicKey == ""
	if byTitle && strings.TrimSpace(o.Title) == "" {
		return nil, nil
	}
	shared := sharedReadEnabled(ctx, o.Project, o.AgentID, false, false, time.Time{})
	var sb strings.Builder
	sb.WriteString(d.selectObsSQL() + ` WHERE project = ? AND `)
	args := []any{o.Project}
	if byTitle {
		sb.WriteString(`title = ?`)
		args = append(args, o.Title)
	} else {
		sb.WriteString(`topic_key = ?`)
		args = append(args, o.TopicKey)
	}
	sb.WriteString(` AND valid_from <= ? AND invalidated_at IS NULL
		   AND (valid_until IS NULL OR valid_until > ?)
		   AND (expires_at IS NULL OR expires_at > ?)
		   AND (agent_id = ?`)
	args = append(args, now.UTC(), now.UTC(), now.UTC(), o.AgentID)
	if shared {
		sb.WriteString(` OR `)
		args = appendSharedKnowledgePredicate(&sb, args, "", o.AgentID, now)
		sb.WriteString(`)`)
	} else {
		sb.WriteString(`)`)
	}
	sb.WriteString(` ORDER BY CASE WHEN agent_id = ? THEN 0 ELSE 1 END,
		   importance DESC, created_at DESC, id ASC LIMIT ?`)
	args = append(args, o.AgentID, conflictHintLimit)
	rows, err := tx.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("storage: list conflict hints: %w", err)
	}
	candidates, err := scanObsList(rows)
	closeErr := rows.Close()
	if err != nil {
		return nil, fmt.Errorf("storage: scan conflict hints: %w", err)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("storage: close conflict hints: %w", closeErr)
	}
	hints := make([]memory.ConflictHint, 0, len(candidates))
	for _, c := range candidates {
		if c.ID == o.ID {
			continue
		}
		scope := "same_topic"
		if byTitle {
			scope = "same_title"
		}
		reason := "same_author_" + scope
		if c.AgentID != o.AgentID {
			reason = "cross_author_" + scope
		}
		if memory.PolarityConflict(c.Content, o.Content) {
			reason += "_opposite_polarity"
		}
		hints = append(hints, memory.ConflictHint{ID: c.ID, AgentID: c.AgentID, Title: c.Title, Reason: reason})
	}
	return hints, nil
}
