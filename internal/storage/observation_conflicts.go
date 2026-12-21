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
	if byTitle {
		// Same-title fallback is only an advisory index; avoid loading full
		// bodies, embeddings or evidence when no topic_key was supplied.
		sb.WriteString(`SELECT id, agent_id, title FROM observations WHERE project = ? AND `)
	} else {
		sb.WriteString(`SELECT id, agent_id, title, content FROM observations WHERE project = ? AND `)
	}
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
	type hintRow struct{ id, agentID, title, content string }
	candidates := make([]hintRow, 0, conflictHintLimit)
	for rows.Next() {
		var c hintRow
		var err error
		if byTitle {
			err = rows.Scan(&c.id, &c.agentID, &c.title)
		} else {
			err = rows.Scan(&c.id, &c.agentID, &c.title, &c.content)
		}
		if err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("storage: scan conflict hints: %w", err)
		}
		candidates = append(candidates, c)
	}
	scanErr := rows.Err()
	closeErr := rows.Close()
	if scanErr != nil {
		return nil, fmt.Errorf("storage: scan conflict hints: %w", scanErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("storage: close conflict hints: %w", closeErr)
	}
	hints := make([]memory.ConflictHint, 0, len(candidates))
	for _, c := range candidates {
		if c.id == o.ID {
			continue
		}
		scope := "same_topic"
		if byTitle {
			scope = "same_title"
		}
		reason := "same_author_" + scope
		if c.agentID != o.AgentID {
			reason = "cross_author_" + scope
		}
		if !byTitle && memory.PolarityConflict(c.content, o.Content) {
			reason += "_opposite_polarity"
		}
		hints = append(hints, memory.ConflictHint{ID: c.id, AgentID: c.agentID, Title: c.title, Reason: reason})
	}
	return hints, nil
}
