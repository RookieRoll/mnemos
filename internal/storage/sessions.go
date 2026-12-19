package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/session"
)

// Sessions returns the session store backed by this DB.
func (d *DB) Sessions() session.Store { return &sessStore{db: d.sql} }

type sessStore struct{ db *dbHandle }

const sessColumns = `id, agent_id, project, goal, summary, reflection, status, outcome_tags, started_at, ended_at, host_session_id, EXISTS(SELECT 1 FROM session_continuity_bindings b WHERE b.session_id=sessions.id)`

func insertSessionRow(ctx context.Context, exec sqlExecer, sess *session.Session) error {
	status := sess.Status
	if status == "" {
		status = session.StatusOK
	}
	tags, err := json.Marshal(coalesceSliceStr(sess.OutcomeTags))
	if err != nil {
		return fmt.Errorf("marshal outcome_tags: %w", err)
	}
	_, err = exec.ExecContext(ctx, `
		INSERT INTO sessions (id, agent_id, project, goal, status, outcome_tags, started_at, host_session_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		sess.ID,
		sess.AgentID,
		nullableStr(sess.Project),
		nullableStr(sess.Goal),
		string(status),
		string(tags),
		sess.StartedAt.UTC(),
		nullableStr(sess.HostSessionID),
	)
	return err
}

func (s *sessStore) Insert(ctx context.Context, sess *session.Session) error {
	if err := insertSessionRow(ctx, s.db, sess); err != nil {
		return fmt.Errorf("insert session: %w", err)
	}
	return nil
}

// InsertManaged commits a new legacy session and its host policy atomically.
func (s *sessStore) InsertManaged(ctx context.Context, sess *session.Session, policy access.Policy) error {
	if policy.Identity.SessionID != sess.ID || policy.Identity.SubjectID != sess.AgentID || policy.Identity.ProjectID != sess.Project {
		return fmt.Errorf("storage: managed session policy scope: %w", access.ErrDenied)
	}
	if _, err := access.Resolve(policy, access.RequestScope{SubjectID: sess.AgentID, ProjectID: sess.Project}); err != nil {
		return fmt.Errorf("storage: managed session policy: %w", err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("storage: begin managed session insert: %w", err)
	}
	defer tx.Rollback()
	if err := insertSessionRow(ctx, tx, sess); err != nil {
		return fmt.Errorf("insert managed session: %w", err)
	}
	if err := insertAccessPolicy(ctx, tx, policy); err != nil {
		return fmt.Errorf("insert managed session policy: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("storage: commit managed session insert: %w", err)
	}
	return nil
}

// ValidateManaged verifies an existing active legacy session and its immutable
// stored policy against the trusted policy without writing anything.
func (s *sessStore) ValidateManaged(ctx context.Context, sessionID string, policy access.Policy) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("storage: begin managed session validation: %w", err)
	}
	defer tx.Rollback()
	var agent, status string
	var project sql.NullString
	var ended sql.NullTime
	err = tx.QueryRowContext(ctx, `SELECT agent_id,project,status,ended_at FROM sessions WHERE id=?`, sessionID).Scan(&agent, &project, &status, &ended)
	if errors.Is(err, sql.ErrNoRows) {
		return access.ErrDenied
	}
	if err != nil {
		return fmt.Errorf("storage: load managed session: %w", err)
	}
	if ended.Valid || status != string(session.StatusOK) || agent != policy.Identity.SubjectID || project.String != policy.Identity.ProjectID || policy.Identity.SessionID != sessionID {
		return access.ErrDenied
	}
	if _, err := access.Resolve(policy, access.RequestScope{SubjectID: agent, ProjectID: project.String}); err != nil {
		return err
	}
	stored, err := scanAccessPolicy(tx.QueryRowContext(ctx, `SELECT `+accessPolicyColumns+` FROM session_access_policies WHERE session_id=?`, sessionID))
	if errors.Is(err, sql.ErrNoRows) {
		return access.ErrDenied
	}
	if err != nil {
		return fmt.Errorf("storage: load managed session policy: %w", err)
	}
	if stored != policy {
		return access.ErrDenied
	}
	if _, err := access.Resolve(stored, access.RequestScope{SubjectID: agent, ProjectID: project.String}); err != nil {
		return err
	}
	return nil
}

// Restore inserts a session verbatim, preserving its ID, status, summary,
// reflection, and start/end timestamps exactly as exported. Sessions must
// keep their original IDs so restored observations' session_id foreign keys
// resolve. INSERT OR IGNORE skips a session whose ID already exists. Returns
// true when a row was actually written.
func (s *sessStore) Restore(ctx context.Context, sess *session.Session) (bool, error) {
	status := sess.Status
	if status == "" {
		status = session.StatusOK
	}
	agentID := sess.AgentID
	if agentID == "" {
		agentID = "default"
	}
	tags, err := json.Marshal(coalesceSliceStr(sess.OutcomeTags))
	if err != nil {
		return false, fmt.Errorf("marshal outcome_tags: %w", err)
	}
	res, err := s.db.ExecContext(ctx, s.db.insertIgnoreSQL(`
		INSERT OR IGNORE INTO sessions
			(id, agent_id, project, goal, summary, reflection, status, outcome_tags, started_at, ended_at, host_session_id)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`),
		sess.ID,
		agentID,
		nullableStr(sess.Project),
		nullableStr(sess.Goal),
		nullableStr(sess.Summary),
		nullableStr(sess.Reflection),
		string(status),
		string(tags),
		sess.StartedAt.UTC(),
		nullableTime(sess.EndedAt),
		nullableStr(sess.HostSessionID),
	)
	if err != nil {
		return false, fmt.Errorf("restore session: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("rows affected: %w", err)
	}
	return n > 0, nil
}

func (s *sessStore) Get(ctx context.Context, id string) (*session.Session, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+sessColumns+` FROM sessions WHERE id = ?`, id)
	return scanSession(row)
}

func (s *sessStore) Close(ctx context.Context, in session.CloseInput) error {
	status := in.Status
	if status == "" {
		status = session.StatusOK
	}
	if !status.Valid() {
		return fmt.Errorf("invalid session status %q", status)
	}
	tags, err := json.Marshal(coalesceSliceStr(in.OutcomeTags))
	if err != nil {
		return fmt.Errorf("marshal outcome_tags: %w", err)
	}
	// We pass ended_at explicitly (Go-side time) rather than using
	// CURRENT_TIMESTAMP so the stored value keeps sub-second precision.
	// Features like replay-since-session-end compare timestamps at ms
	// granularity; a whole-second floor would merge nearby events.
	res, err := s.db.ExecContext(ctx, `
		UPDATE sessions
		   SET summary      = ?,
		       reflection   = ?,
		       status       = ?,
		       outcome_tags = ?,
		       ended_at     = ?
		 WHERE id = ? AND ended_at IS NULL`,
		nullableStr(in.Summary), nullableStr(in.Reflection),
		string(status), string(tags), time.Now().UTC(), in.ID)
	if err != nil {
		return fmt.Errorf("close session: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return session.ErrNotFound
	}
	return nil
}

func (s *sessStore) Recent(ctx context.Context, agentID string, limit int) ([]session.Session, error) {
	if limit <= 0 {
		limit = 10
	}
	args := []any{limit}
	query := `SELECT ` + sessColumns + ` FROM sessions`
	if agentID != "" {
		query += ` WHERE agent_id = ?`
		args = []any{agentID, limit}
	}
	query += ` ORDER BY started_at DESC LIMIT ?`

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("recent: %w", err)
	}
	defer rows.Close()

	var out []session.Session
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *sess)
	}
	return out, rows.Err()
}

func (s *sessStore) RecentInProject(ctx context.Context, agentID, project string, limit int) ([]session.Session, error) {
	if limit <= 0 {
		limit = 10
	}
	query := `SELECT ` + sessColumns + ` FROM sessions WHERE project = ?`
	args := []any{project}
	if agentID != "" {
		query += ` AND agent_id = ?`
		args = append(args, agentID)
	}
	query += ` ORDER BY started_at DESC LIMIT ?`
	args = append(args, limit)
	out, err := s.list(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("recent in project: %w", err)
	}
	return out, nil
}

// SetGoalIfEmpty updates goal only when the session is still open (ended_at
// IS NULL) and has no goal yet (NULL or empty string). A missed update is
// not an error — the UserPromptSubmit hook calls this on every prompt and
// only the first should land.
func (s *sessStore) SetGoalIfEmpty(ctx context.Context, id, goal string) error {
	if id == "" || goal == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE sessions
		   SET goal = ?
		 WHERE id = ?
		   AND ended_at IS NULL
		   AND (goal IS NULL OR goal = '')`,
		goal, id)
	if err != nil {
		return fmt.Errorf("set goal: %w", err)
	}
	return nil
}

func (s *sessStore) ListOpen(ctx context.Context, project string) ([]session.Session, error) {
	query := `SELECT ` + sessColumns + ` FROM sessions WHERE ended_at IS NULL`
	args := []any{}
	if project != "" {
		query += ` AND project = ?`
		args = append(args, project)
	}
	query += ` ORDER BY started_at DESC`
	out, err := s.list(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list open: %w", err)
	}
	return out, nil
}

func (s *sessStore) ListOpenByHost(ctx context.Context, hostSessionID string) ([]session.Session, error) {
	if hostSessionID == "" {
		return nil, nil
	}
	out, err := s.list(ctx, `SELECT `+sessColumns+` FROM sessions
		 WHERE ended_at IS NULL AND host_session_id = ?
		 ORDER BY started_at DESC`, hostSessionID)
	if err != nil {
		return nil, fmt.Errorf("list open by host: %w", err)
	}
	return out, nil
}

// list runs a session query and scans every row.
func (s *sessStore) list(ctx context.Context, query string, args ...any) ([]session.Session, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []session.Session
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *sess)
	}
	return out, rows.Err()
}

func (s *sessStore) Current(ctx context.Context, agentID string) (*session.Session, error) {
	args := []any{}
	query := `SELECT ` + sessColumns + ` FROM sessions WHERE ended_at IS NULL AND NOT EXISTS(SELECT 1 FROM session_continuity_bindings b WHERE b.session_id=sessions.id)`
	if agentID != "" {
		query += ` AND agent_id = ?`
		args = append(args, agentID)
	}
	query += ` ORDER BY started_at DESC LIMIT 1`
	row := s.db.QueryRowContext(ctx, query, args...)
	sess, err := scanSession(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, session.ErrNotFound
		}
		return nil, err
	}
	return sess, nil
}

type scanner interface {
	Scan(dest ...any) error
}

func scanSession(row scanner) (*session.Session, error) {
	var sess session.Session
	var project, goal, summary, reflection, hostSessionID sql.NullString
	var status string
	var outcomeTags string
	var endedAt sql.NullTime
	if err := row.Scan(
		&sess.ID, &sess.AgentID, &project, &goal, &summary, &reflection,
		&status, &outcomeTags, &sess.StartedAt, &endedAt, &hostSessionID, &sess.ContinuityBound,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, session.ErrNotFound
		}
		return nil, fmt.Errorf("scan session: %w", err)
	}
	sess.Project = project.String
	sess.Goal = goal.String
	sess.Summary = summary.String
	sess.Reflection = reflection.String
	sess.HostSessionID = hostSessionID.String
	sess.Status = session.Status(status)
	_ = json.Unmarshal([]byte(outcomeTags), &sess.OutcomeTags)
	sess.EndedAt = nullableTimePtr(endedAt)
	return &sess, nil
}
