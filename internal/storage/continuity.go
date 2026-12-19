package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"unicode/utf8"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/continuity"
)

// Continuity returns the atomic persistence adapter for session progress.
func (d *DB) Continuity() continuity.Store { return &continuityStore{db: d.sql} }

type continuityStore struct{ db *dbHandle }

func lockContinuityStart(ctx context.Context, tx *sql.Tx, d *dbHandle, agent, workspaceKey, harness, startKey string) error {
	if !d.isPostgres() {
		return nil
	}
	key := agent + "\x1f" + workspaceKey + "\x1f" + harness + "\x1f" + startKey
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, key); err != nil {
		return fmt.Errorf("storage: lock continuity start: %w", err)
	}
	return nil
}

func (s *continuityStore) Open(ctx context.Context, in continuity.OpenRecord) (*continuity.OpenResult, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("storage: begin continuity open: %w", err)
	}
	defer tx.Rollback()
	if err := lockContinuityStart(ctx, tx, s.db, in.Input.AgentID, in.Workspace.Key, in.Input.HarnessKind, in.Input.StartKey); err != nil {
		return nil, err
	}
	now := s.db.normalizeTime(in.Now)
	result := &continuity.OpenResult{ProtocolVersion: 1, AgentID: in.Input.AgentID, Project: in.Input.Project, WorkspaceKey: in.Workspace.Key, WorkspaceRoot: in.Workspace.Root}
	var hash string
	var ended sql.NullTime
	err = tx.QueryRowContext(ctx, `SELECT b.session_id,b.start_request_hash,s.started_at,s.ended_at FROM session_continuity_bindings b JOIN sessions s ON s.id=b.session_id WHERE b.agent_id=? AND b.workspace_key=? AND b.harness_kind=? AND b.start_key=?`, in.Input.AgentID, in.Workspace.Key, in.Input.HarnessKind, in.Input.StartKey).Scan(&result.SessionID, &hash, &result.StartedAt, &ended)
	if err == nil {
		if hash != in.RequestHash || ended.Valid {
			return nil, continuity.ErrConflict
		}
		result.Status = "replayed"
	} else if errors.Is(err, sql.ErrNoRows) {
		if _, err = tx.ExecContext(ctx, `INSERT INTO sessions(id,agent_id,project,goal,status,outcome_tags,started_at,host_session_id) VALUES(?,?,?,?,'ok','[]',?,?)`, in.SessionID, in.Input.AgentID, nullableStr(in.Input.Project), nullableStr(in.Input.Goal), now, nullableStr(in.Input.HostSessionID)); err != nil {
			return nil, fmt.Errorf("storage: insert continuity session: %w", err)
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO session_continuity_bindings(session_id,agent_id,workspace_key,workspace_root,harness_kind,host_session_id,start_key,start_request_hash) VALUES(?,?,?,?,?,?,?,?)`, in.SessionID, in.Input.AgentID, in.Workspace.Key, in.Workspace.Root, in.Input.HarnessKind, in.Input.HostSessionID, in.Input.StartKey, in.RequestHash); err != nil {
			return nil, fmt.Errorf("storage: insert session binding: %w", err)
		}
		result.SessionID = in.SessionID
		result.StartedAt = now
		result.Status = "applied"
	} else {
		return nil, fmt.Errorf("storage: lookup continuity start: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("storage: commit continuity open: %w", err)
	}
	return result, nil
}

// LookupOpen returns the persisted binding and session state for replay checks.
func (s *continuityStore) LookupOpen(ctx context.Context, in continuity.OpenRecord) (*continuity.OpenState, error) {
	return lookupContinuityOpen(ctx, s.db, in)
}

type rowQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func lookupContinuityOpen(ctx context.Context, q rowQuerier, in continuity.OpenRecord) (*continuity.OpenState, error) {
	var st continuity.OpenState
	var project sql.NullString
	var ended sql.NullTime
	err := q.QueryRowContext(ctx, `SELECT b.session_id,b.agent_id,b.workspace_key,b.workspace_root,b.harness_kind,b.start_key,b.start_request_hash,s.project,s.status,s.started_at,s.ended_at
FROM session_continuity_bindings b JOIN sessions s ON s.id=b.session_id
WHERE b.agent_id=? AND b.workspace_key=? AND b.harness_kind=? AND b.start_key=?`, in.Input.AgentID, in.Workspace.Key, in.Input.HarnessKind, in.Input.StartKey).Scan(
		&st.SessionID, &st.AgentID, &st.WorkspaceKey, &st.WorkspaceRoot, &st.HarnessKind, &st.StartKey, &st.RequestHash,
		&project, &st.Status, &st.StartedAt, &ended)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("storage: lookup continuity start: %w", err)
	}
	st.Project = project.String
	st.Ended = ended.Valid
	return &st, nil
}

// OpenManaged commits a new continuity session, binding and policy atomically,
// or verifies an idempotent replay without writing anything.
func (s *continuityStore) OpenManaged(ctx context.Context, in continuity.OpenRecord, policy access.Policy) (*continuity.OpenResult, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("storage: begin managed continuity open: %w", err)
	}
	defer tx.Rollback()
	if err := lockContinuityStart(ctx, tx, s.db, in.Input.AgentID, in.Workspace.Key, in.Input.HarnessKind, in.Input.StartKey); err != nil {
		return nil, err
	}
	now := s.db.normalizeTime(in.Now)
	existing, err := lookupContinuityOpen(ctx, tx, in)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		if existing.RequestHash != in.RequestHash || existing.Ended || existing.Status != "ok" ||
			existing.AgentID != in.Input.AgentID || existing.Project != in.Input.Project ||
			existing.WorkspaceKey != in.Workspace.Key || existing.WorkspaceRoot != in.Workspace.Root ||
			existing.HarnessKind != in.Input.HarnessKind || existing.StartKey != in.Input.StartKey {
			return nil, continuity.ErrConflict
		}
		// A candidate policy cannot authorize an already existing replay identity.
		if policy.Identity.SessionID != existing.SessionID {
			return nil, continuity.ErrConflict
		}
		stored, err := scanAccessPolicy(tx.QueryRowContext(ctx, `SELECT `+accessPolicyColumns+` FROM session_access_policies WHERE session_id=?`, existing.SessionID))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, access.ErrDenied
		}
		if err != nil {
			return nil, fmt.Errorf("storage: load managed continuity policy: %w", err)
		}
		if stored != policy {
			return nil, access.ErrDenied
		}
		if stored.Identity.SessionID != existing.SessionID || stored.Identity.SubjectID != existing.AgentID ||
			stored.Identity.ProjectID != existing.Project || stored.Identity.WorkspaceID != existing.WorkspaceKey {
			return nil, access.ErrDenied
		}
		if _, err := access.Resolve(stored, access.RequestScope{SubjectID: existing.AgentID, ProjectID: existing.Project}); err != nil {
			return nil, err
		}
		return &continuity.OpenResult{
			ProtocolVersion: 1, Status: "replayed", SessionID: existing.SessionID, StartedAt: existing.StartedAt,
			AgentID: existing.AgentID, Project: existing.Project, WorkspaceKey: existing.WorkspaceKey, WorkspaceRoot: existing.WorkspaceRoot,
		}, nil
	}
	if policy.Identity.SessionID != in.SessionID || policy.Identity.SubjectID != in.Input.AgentID ||
		policy.Identity.ProjectID != in.Input.Project || policy.Identity.WorkspaceID != in.Workspace.Key {
		return nil, access.ErrDenied
	}
	if _, err := access.Resolve(policy, access.RequestScope{SubjectID: in.Input.AgentID, ProjectID: in.Input.Project}); err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO sessions(id,agent_id,project,goal,status,outcome_tags,started_at,host_session_id) VALUES(?,?,?,?,'ok','[]',?,?)`, in.SessionID, in.Input.AgentID, nullableStr(in.Input.Project), nullableStr(in.Input.Goal), now, nullableStr(in.Input.HostSessionID)); err != nil {
		return nil, fmt.Errorf("storage: insert continuity session: %w", err)
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO session_continuity_bindings(session_id,agent_id,workspace_key,workspace_root,harness_kind,host_session_id,start_key,start_request_hash) VALUES(?,?,?,?,?,?,?,?)`, in.SessionID, in.Input.AgentID, in.Workspace.Key, in.Workspace.Root, in.Input.HarnessKind, in.Input.HostSessionID, in.Input.StartKey, in.RequestHash); err != nil {
		return nil, fmt.Errorf("storage: insert session binding: %w", err)
	}
	if err = insertAccessPolicy(ctx, tx, policy); err != nil {
		return nil, fmt.Errorf("storage: insert continuity session policy: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("storage: commit managed continuity open: %w", err)
	}
	return &continuity.OpenResult{
		ProtocolVersion: 1, Status: "applied", SessionID: in.SessionID, StartedAt: now,
		AgentID: in.Input.AgentID, Project: in.Input.Project, WorkspaceKey: in.Workspace.Key, WorkspaceRoot: in.Workspace.Root,
	}, nil
}

func checkpointConflict(revision int64) error {
	return &continuity.Error{Code: "conflict", Message: "checkpoint revision or request conflicts", CurrentRevision: &revision, Cause: continuity.ErrConflict}
}

func (s *continuityStore) Checkpoint(ctx context.Context, in continuity.Mutation) (*continuity.CheckpointResult, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("storage: begin checkpoint: %w", err)
	}
	defer tx.Rollback()
	if s.db.isPostgres() {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "checkpoint:"+in.Input.SessionID); err != nil {
			return nil, fmt.Errorf("storage: lock checkpoint: %w", err)
		}
	}
	var ended, updated sql.NullTime
	var revision sql.NullInt64
	var id, hash sql.NullString
	now := s.db.normalizeTime(in.Now)
	err = tx.QueryRowContext(ctx, `SELECT s.ended_at,c.revision,c.last_request_id,c.last_request_hash,c.updated_at FROM sessions s JOIN session_continuity_bindings b ON b.session_id=s.id LEFT JOIN session_checkpoints c ON c.session_id=s.id WHERE s.id=? AND s.agent_id=? AND b.agent_id=? AND b.workspace_key=?`+s.db.forUpdateOf("s"), in.Input.SessionID, in.Input.AgentID, in.Input.AgentID, in.Workspace.Key).Scan(&ended, &revision, &id, &hash, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, continuity.ErrUnavailable
	}
	if err != nil {
		return nil, fmt.Errorf("storage: lookup checkpoint: %w", err)
	}
	current := revision.Int64
	result := &continuity.CheckpointResult{ProtocolVersion: 1, SessionID: in.Input.SessionID}
	if id.Valid && id.String == in.Input.RequestID {
		if hash.String != in.RequestHash {
			return nil, checkpointConflict(current)
		}
		result.Status = "replayed"
		result.Revision = current
		result.UpdatedAt = updated.Time
	} else {
		if in.Input.ExpectedRevision == nil || *in.Input.ExpectedRevision != current || current == math.MaxInt64 {
			return nil, checkpointConflict(current)
		}
		if ended.Valid && in.Input.Action != "clear" {
			return nil, checkpointConflict(current)
		}
		var payload any
		visibility := "owner"
		if in.Input.Action == "save" {
			p := *in.Input.Payload
			if in.Sample != nil {
				p.Workspace = in.Sample(ctx)
			}
			data, err := json.Marshal(p)
			if err != nil || len(data) > continuity.MaxPayloadBytes {
				return nil, &continuity.Error{Code: "validation", Message: "complete checkpoint exceeds byte budget", Cause: continuity.ErrValidation}
			}
			payload = string(data)
			visibility = in.Input.Visibility
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO session_checkpoints(session_id,revision,payload,visibility,updated_at,last_request_id,last_request_hash) VALUES(?,?,?,?,?,?,?) ON CONFLICT(session_id) DO UPDATE SET revision=excluded.revision,payload=excluded.payload,visibility=excluded.visibility,updated_at=excluded.updated_at,last_request_id=excluded.last_request_id,last_request_hash=excluded.last_request_hash`, in.Input.SessionID, current+1, payload, visibility, now, in.Input.RequestID, in.RequestHash)
		if err != nil {
			return nil, fmt.Errorf("storage: replace checkpoint: %w", err)
		}
		result.Status = "applied"
		result.Revision = current + 1
		result.UpdatedAt = now
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("storage: commit checkpoint: %w", err)
	}
	return result, nil
}

func (s *continuityStore) Read(ctx context.Context, in continuity.ReadScope) (*continuity.Snapshot, error) {
	if in.Limit < 1 || in.Limit > 20 {
		return nil, fmt.Errorf("storage: continuity window requires 1..20 entries: %w", continuity.ErrValidation)
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("storage: begin continuity read: %w", err)
	}
	defer tx.Rollback()
	out := &continuity.Snapshot{}
	err = tx.QueryRowContext(ctx, `SELECT b.workspace_root FROM sessions s JOIN session_continuity_bindings b ON b.session_id=s.id WHERE s.id=? AND s.agent_id=? AND b.agent_id=? AND b.workspace_key=? AND (?='' OR s.project=?)`, in.SessionID, in.AgentID, in.AgentID, in.WorkspaceKey, in.FixedProjectID, in.FixedProjectID).Scan(&out.Root)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, continuity.ErrUnavailable
	}
	if err != nil {
		return nil, fmt.Errorf("storage: read continuity binding: %w", err)
	}
	// Read no checkpoint or summary bodies in this cursor. Streaming the whole
	// visible set preserves conservative ambiguity without retaining history in
	// Go. Time values are compared in Go, rather than rounded SQL date functions
	// or textual ORDER BY that can reorder equivalent/nearby timestamps.
	var query string
	var args []any
	if in.BoundProjectID != "" {
		// Managed bindings keep owner-private progress to the exact bound
		// session while explicit workspace publication shares only within the
		// same project and workspace.
		query = `SELECT s.id,s.ended_at,c.revision,c.updated_at FROM sessions s JOIN session_continuity_bindings b ON b.session_id=s.id LEFT JOIN session_checkpoints c ON c.session_id=s.id WHERE b.workspace_key=? AND s.project=? AND ((c.payload IS NOT NULL AND (c.visibility='workspace' OR (s.id=? AND s.agent_id=?))) OR (c.session_id IS NULL AND s.id=? AND s.agent_id=? AND s.ended_at IS NOT NULL AND s.summary IS NOT NULL AND s.summary!='')`
		args = []any{in.WorkspaceKey, in.BoundProjectID, in.SessionID, in.AgentID, in.SessionID, in.AgentID}
		if in.SourceSessionID != "" {
			query += ` OR (c.session_id IS NOT NULL AND c.payload IS NULL AND s.id=? AND s.agent_id=?)`
			args = append(args, in.SessionID, in.AgentID)
		}
		query += `)`
	} else if in.FixedProjectID != "" {
		query = `SELECT s.id,s.ended_at,c.revision,c.updated_at FROM sessions s JOIN session_continuity_bindings b ON b.session_id=s.id LEFT JOIN session_checkpoints c ON c.session_id=s.id WHERE b.workspace_key=? AND s.agent_id=? AND s.project=? AND ((c.payload IS NOT NULL AND (c.visibility='workspace' OR (s.id=? AND s.agent_id=?))) OR (c.session_id IS NULL AND s.id=? AND s.agent_id=? AND s.ended_at IS NOT NULL AND s.summary IS NOT NULL AND s.summary!='')`
		args = []any{in.WorkspaceKey, in.AgentID, in.FixedProjectID, in.SessionID, in.AgentID, in.SessionID, in.AgentID}
		if in.SourceSessionID != "" {
			query += ` OR (c.session_id IS NOT NULL AND c.payload IS NULL AND s.id=? AND s.agent_id=?)`
			args = append(args, in.SessionID, in.AgentID)
		}
		query += `)`
	} else {
		query = `SELECT s.id,s.ended_at,c.revision,c.updated_at FROM sessions s JOIN session_continuity_bindings b ON b.session_id=s.id LEFT JOIN session_checkpoints c ON c.session_id=s.id WHERE b.workspace_key=? AND ((c.payload IS NOT NULL AND (s.agent_id=? OR c.visibility='workspace')) OR (c.session_id IS NULL AND s.agent_id=? AND s.ended_at IS NOT NULL AND s.summary IS NOT NULL AND s.summary!='')`
		args = []any{in.WorkspaceKey, in.AgentID, in.AgentID}
		if in.SourceSessionID != "" {
			query += ` OR (c.session_id IS NOT NULL AND c.payload IS NULL AND s.agent_id=?)`
			args = append(args, in.AgentID)
		}
		query += `)`
	}
	if in.SourceSessionID != "" {
		query += ` AND s.id=?`
		args = append(args, in.SourceSessionID)
	} else {
		query += ` AND s.id!=?`
		args = append(args, in.SessionID)
		if in.Task != "" {
			query += ` AND c.payload IS NOT NULL AND ` + s.db.jsonTaskPath("c") + `=?`
			args = append(args, in.Task)
		}
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("storage: read continuity sources: %w", err)
	}
	type entry struct {
		id string
		at sql.NullTime
	}
	window := make([]entry, 0, in.Limit)
	newer := func(a, b entry) bool {
		if a.at.Time.Equal(b.at.Time) {
			return a.id < b.id
		}
		return a.at.Time.After(b.at.Time)
	}
	for rows.Next() {
		var candidate entry
		var ended, updated sql.NullTime
		var revision sql.NullInt64
		if err := rows.Scan(&candidate.id, &ended, &revision, &updated); err != nil {
			rows.Close()
			return nil, fmt.Errorf("storage: scan continuity metadata: %w", err)
		}
		candidate.at = ended
		if revision.Valid {
			candidate.at = updated
		}
		out.Matched++
		index := sort.Search(len(window), func(i int) bool { return newer(candidate, window[i]) })
		if index >= in.Limit {
			continue
		}
		if len(window) < in.Limit {
			window = append(window, entry{})
		}
		copy(window[index+1:], window[index:])
		window[index] = candidate
	}
	err = rows.Err()
	closeErr := rows.Close()
	if err != nil {
		return nil, fmt.Errorf("storage: read continuity metadata: %w", err)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("storage: close continuity metadata: %w", closeErr)
	}
	// Drain before issuing further queries on the single connection. All body
	// lookups share this read snapshot with visibility, count and ordering.
	// Legacy summaries are limited in SQL to 4096 bytes plus enough trailing
	// bytes for boundedSummary to trim a partial UTF-8 rune safely.
	for _, candidate := range window {
		var source continuity.Source
		var ended, updated sql.NullTime
		var summary, payload, visibility sql.NullString
		var revision sql.NullInt64
		row := tx.QueryRowContext(ctx, `SELECT s.id,s.agent_id,b.harness_kind,s.ended_at,CASE WHEN c.session_id IS NULL THEN `+s.db.boundedSummaryExpr("s")+` ELSE NULL END,c.revision,c.payload,c.visibility,c.updated_at FROM sessions s JOIN session_continuity_bindings b ON b.session_id=s.id LEFT JOIN session_checkpoints c ON c.session_id=s.id WHERE s.id=?`, candidate.id)
		if err := row.Scan(&source.SessionID, &source.AgentID, &source.HarnessKind, &ended, &summary, &revision, &payload, &visibility, &updated); err != nil {
			return nil, fmt.Errorf("storage: read continuity window body: %w", err)
		}
		source.SessionClosed = ended.Valid
		source.Visibility = "owner"
		if revision.Valid {
			source.Revision = revision.Int64
			source.RecordedAt = updated.Time
			source.Visibility = visibility.String
			if payload.Valid {
				var body continuity.Payload
				if err := json.Unmarshal([]byte(payload.String), &body); err != nil {
					return nil, fmt.Errorf("storage: invalid stored checkpoint: %w", err)
				}
				source.SourceKind = "checkpoint"
				source.Payload = &body
				source.State = body.State
			} else {
				source.SourceKind = "cleared"
			}
		} else {
			source.SourceKind = "session_summary"
			source.RecordedAt = ended.Time
			source.Summary = boundedSummary(summary.String, 4096)
		}
		out.Sources = append(out.Sources, source)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("storage: finish continuity snapshot: %w", err)
	}
	return out, nil
}

func boundedSummary(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	s = s[:maxBytes]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// HasContinuity reports whether a logical export would omit local continuity state.
func (d *DB) HasContinuity(ctx context.Context) (bool, error) {
	var found bool
	err := d.sql.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM session_continuity_bindings)`).Scan(&found)
	return found, err
}
