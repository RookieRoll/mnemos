package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/oklog/ulid/v2"
)

// PersonalSession is a server-bound, single-owner session for the personal
// scope. It has no project and is never visible to project/global domains.
type PersonalSession struct {
	ID          string
	OwnerID     string
	Goal        string
	Summary     string
	Reflection  string
	Status      string
	OutcomeTags []string
	StartedAt   time.Time
	EndedAt     *time.Time
}

// PersonalSessionStore persists personal sessions.
type PersonalSessionStore struct{ db *dbHandle }

func (d *DB) PersonalSessions() *PersonalSessionStore { return &PersonalSessionStore{db: d.sql} }

func (s *PersonalSessionStore) Open(ctx context.Context, owner, goal string) (*PersonalSession, error) {
	if owner == "" {
		return nil, fmt.Errorf("storage: personal session owner required")
	}
	sess := &PersonalSession{ID: ulid.Make().String(), OwnerID: owner, Goal: goal, Status: "ok", StartedAt: time.Now().UTC(), OutcomeTags: []string{}}
	tags, _ := json.Marshal(sess.OutcomeTags)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO personal_sessions(id,owner_id,goal,outcome_tags,started_at) VALUES(?,?,?,?,?)`,
		sess.ID, sess.OwnerID, nullableStr(sess.Goal), string(tags), sess.StartedAt); err != nil {
		return nil, fmt.Errorf("storage: open personal session: %w", err)
	}
	return sess, nil
}

func (s *PersonalSessionStore) Get(ctx context.Context, id string) (*PersonalSession, error) {
	var sess PersonalSession
	var goal, summary, reflection, tags sql.NullString
	var ended sql.NullTime
	err := s.db.QueryRowContext(ctx, `SELECT id,owner_id,COALESCE(goal,''),COALESCE(summary,''),COALESCE(reflection,''),status,outcome_tags,started_at,ended_at FROM personal_sessions WHERE id=?`, id).
		Scan(&sess.ID, &sess.OwnerID, &goal, &summary, &reflection, &sess.Status, &tags, &sess.StartedAt, &ended)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, sql.ErrNoRows
	}
	if err != nil {
		return nil, fmt.Errorf("storage: get personal session: %w", err)
	}
	sess.Goal, sess.Summary, sess.Reflection = goal.String, summary.String, reflection.String
	_ = json.Unmarshal([]byte(tags.String), &sess.OutcomeTags)
	if ended.Valid {
		t := ended.Time.UTC()
		sess.EndedAt = &t
	}
	return &sess, nil
}

func (s *PersonalSessionStore) OwnerOf(ctx context.Context, id string) (string, error) {
	var owner string
	err := s.db.QueryRowContext(ctx, `SELECT owner_id FROM personal_sessions WHERE id=?`, id).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", sql.ErrNoRows
	}
	return owner, err
}

func (s *PersonalSessionStore) Close(ctx context.Context, id, owner, status, summary, reflection string, tags []string) error {
	if owner == "" {
		return fmt.Errorf("storage: personal session owner required")
	}
	if status == "" {
		status = "ok"
	}
	raw, _ := json.Marshal(coalesceSliceStr(tags))
	res, err := s.db.ExecContext(ctx, `UPDATE personal_sessions SET summary=?, reflection=?, status=?, outcome_tags=?, ended_at=? WHERE id=? AND owner_id=? AND ended_at IS NULL`,
		nullableStr(summary), nullableStr(reflection), status, string(raw), time.Now().UTC(), id, owner)
	if err != nil {
		return fmt.Errorf("storage: close personal session: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// PersonalSessionOwner implements the memory personal session binding check.
func (s *obsStore) PersonalSessionOwner(ctx context.Context, id string) (string, error) {
	var owner string
	err := s.db.QueryRowContext(ctx, `SELECT owner_id FROM personal_sessions WHERE id=?`, id).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("storage: personal session not found")
	}
	return owner, err
}

// PersonalCheckpoint is the owner-only checkpoint bound to one personal session.
type PersonalCheckpoint struct {
	SessionID       string
	OwnerID         string
	Revision        int64
	Payload         *string
	Visibility      string
	UpdatedAt       time.Time
	LastRequestID   string
	LastRequestHash string
}

type PersonalCheckpointStore struct{ db *dbHandle }

func (d *DB) PersonalCheckpoints() *PersonalCheckpointStore {
	return &PersonalCheckpointStore{db: d.sql}
}

func (s *PersonalCheckpointStore) Save(ctx context.Context, owner, sessionID string, expectedRevision int64, requestID, requestHash string, payload *string, now time.Time) (revision int64, applied, replayed bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, false, fmt.Errorf("storage: begin personal checkpoint: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var sessionOwner string
	var ended sql.NullTime
	if err := tx.QueryRowContext(ctx, `SELECT owner_id,ended_at FROM personal_sessions WHERE id=?`+s.db.forUpdate(), sessionID).Scan(&sessionOwner, &ended); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, false, false, fmt.Errorf("storage: personal checkpoint session unavailable")
		}
		return 0, false, false, fmt.Errorf("storage: load personal checkpoint session: %w", err)
	}
	if sessionOwner != owner || ended.Valid {
		return 0, false, false, fmt.Errorf("storage: personal checkpoint scope denied")
	}
	var current int64
	var lastID, lastHash string
	err = tx.QueryRowContext(ctx, `SELECT revision,last_request_id,last_request_hash FROM personal_checkpoints WHERE session_id=?`+s.db.forUpdate(), sessionID).Scan(&current, &lastID, &lastHash)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, false, false, fmt.Errorf("storage: load personal checkpoint: %w", err)
	}
	if err == nil && lastID == requestID {
		if lastHash != requestHash {
			return 0, false, false, fmt.Errorf("storage: personal checkpoint request conflict: %w", errCheckpointConflict{})
		}
		return current, false, true, nil
	}
	if current != expectedRevision {
		return 0, false, false, fmt.Errorf("storage: personal checkpoint revision conflict: %w", errCheckpointConflict{})
	}
	revision = current + 1
	if _, err := tx.ExecContext(ctx, `INSERT INTO personal_checkpoints(session_id,owner_id,revision,payload,visibility,updated_at,last_request_id,last_request_hash) VALUES(?,?,?,?,'owner',?,?,?)
		ON CONFLICT(session_id) DO UPDATE SET owner_id=excluded.owner_id,revision=excluded.revision,payload=excluded.payload,visibility='owner',updated_at=excluded.updated_at,last_request_id=excluded.last_request_id,last_request_hash=excluded.last_request_hash`,
		sessionID, owner, revision, payload, now.UTC(), requestID, requestHash); err != nil {
		return 0, false, false, fmt.Errorf("storage: write personal checkpoint: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, false, false, fmt.Errorf("storage: commit personal checkpoint: %w", err)
	}
	return revision, true, false, nil
}

type errCheckpointConflict struct{}

func (errCheckpointConflict) Error() string { return "conflict" }

// IsConflict reports whether err is a personal checkpoint conflict.
func IsPersonalCheckpointConflict(err error) bool {
	var c errCheckpointConflict
	return errors.As(err, &c)
}

func (s *PersonalCheckpointStore) Get(ctx context.Context, owner, sessionID string) (*PersonalCheckpoint, error) {
	var cp PersonalCheckpoint
	var payload sql.NullString
	var ended sql.NullTime
	err := s.db.QueryRowContext(ctx, `SELECT c.session_id,c.owner_id,c.revision,c.payload,c.visibility,c.updated_at,c.last_request_id,c.last_request_hash,s.ended_at
		FROM personal_checkpoints c JOIN personal_sessions s ON s.id=c.session_id WHERE c.session_id=? AND c.owner_id=? AND s.owner_id=?`, sessionID, owner, owner).
		Scan(&cp.SessionID, &cp.OwnerID, &cp.Revision, &payload, &cp.Visibility, &cp.UpdatedAt, &cp.LastRequestID, &cp.LastRequestHash, &ended)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, sql.ErrNoRows
	}
	if err != nil {
		return nil, fmt.Errorf("storage: get personal checkpoint: %w", err)
	}
	if payload.Valid {
		v := payload.String
		cp.Payload = &v
	}
	return &cp, nil
}
