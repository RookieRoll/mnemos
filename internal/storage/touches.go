package storage

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/polyxmedia/mnemos/internal/memory"
)

// Touches returns the file-heat-map store backed by this DB.
func (d *DB) Touches() memory.TouchStore { return &touchStore{db: d.sql} }

type touchStore struct{ db *dbHandle }

func (s *touchStore) Record(ctx context.Context, in memory.TouchInput) error {
	if in.Path == "" {
		return fmt.Errorf("touch: path required")
	}
	agent := in.AgentID
	if agent == "" {
		agent = "default"
	}
	query := `
		INSERT OR REPLACE INTO file_touches (
			project, agent_id, path, session_id, note, touched_at
		) VALUES (?, ?, ?, ?, ?, ?)`
	if s.db.isPostgres() {
		query = `
		INSERT INTO file_touches (
			project, agent_id, path, session_id, note, touched_at
		) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (project, agent_id, path, session_id, touched_at) DO UPDATE SET note = EXCLUDED.note`
	}
	_, err := s.db.ExecContext(ctx, query,
		in.Project, agent, in.Path,
		nullableStr(in.SessionID), nullableStr(in.Note), time.Now().UTC(),
	)
	if err != nil {
		return fmt.Errorf("record touch: %w", err)
	}
	return nil
}

func (s *touchStore) Hot(ctx context.Context, agentID, project string, limit int) ([]memory.HotFile, error) {
	if limit <= 0 {
		limit = 10
	}
	args := []any{}
	where := []string{}
	if agentID != "" {
		where = append(where, `agent_id = ?`)
		args = append(args, agentID)
	}
	if project != "" {
		where = append(where, `project = ?`)
		args = append(args, project)
	}
	return s.hot(ctx, where, args, limit)
}

// SessionHot returns the files touched in one session, most-touched first.
// An empty sessionID returns nothing: touches recorded with no session
// belong to no session's summary.
func (s *touchStore) SessionHot(ctx context.Context, sessionID string, limit int) ([]memory.HotFile, error) {
	if sessionID == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 10
	}
	return s.hot(ctx, []string{`session_id = ?`}, []any{sessionID}, limit)
}

// hot runs the grouped heat-map query under the given WHERE clauses.
func (s *touchStore) hot(ctx context.Context, where []string, args []any, limit int) ([]memory.HotFile, error) {
	query := `
		SELECT project, agent_id, path, COUNT(*) AS touches, MAX(touched_at) AS last_touched
		  FROM file_touches`
	if len(where) > 0 {
		query += ` WHERE ` + joinAnd(where)
	}
	query += `
		 GROUP BY project, agent_id, path
		 ORDER BY touches DESC, last_touched DESC
		 LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("hot files: %w", err)
	}
	defer rows.Close()

	var out []memory.HotFile
	for rows.Next() {
		var hf memory.HotFile
		var lastTouched any
		if err := rows.Scan(&hf.Project, &hf.AgentID, &hf.Path, &hf.TouchCount, &lastTouched); err != nil {
			return nil, fmt.Errorf("scan hot: %w", err)
		}
		switch v := lastTouched.(type) {
		case time.Time:
			hf.LastTouched = v.UTC()
		case string:
			hf.LastTouched = parseSQLiteTime(v)
		case []byte:
			hf.LastTouched = parseSQLiteTime(string(v))
		}
		out = append(out, hf)
	}
	return out, rows.Err()
}

// parseSQLiteTime accepts the various shapes SQLite returns for datetime
// values (native time.Time via the driver, or RFC3339/UTC string layouts)
// and returns a best-effort time.Time. Falls back to zero on bad input.
func parseSQLiteTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{
		time.RFC3339Nano, time.RFC3339,
		"2006-01-02 15:04:05.999999999 -0700 MST",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func joinAnd(parts []string) string {
	s := ""
	for i, p := range parts {
		if i > 0 {
			s += " AND "
		}
		s += p
	}
	return s
}
