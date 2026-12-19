package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/polyxmedia/mnemos/internal/access"
)

// Access returns the persistence adapter for host-authorized session policies.
func (d *DB) Access() access.Repository { return accessStore{db: d.sql} }

type accessStore struct{ db *dbHandle }

func (accessStore) AtomicPolicyWrite() {}

const accessPolicyColumns = `host_id,subject_id,project_id,workspace_id,host_instance,session_id,mode,writer_id,recall,inject,capture,touch`

type sqlExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func scanAccessPolicy(row *sql.Row) (access.Policy, error) {
	var p access.Policy
	err := row.Scan(
		&p.Identity.HostID, &p.Identity.SubjectID, &p.Identity.ProjectID, &p.Identity.WorkspaceID, &p.Identity.HostInstance, &p.Identity.SessionID,
		&p.Mode, &p.WriterID, &p.Recall, &p.Inject, &p.Capture, &p.Touch)
	return p, err
}

func insertAccessPolicy(ctx context.Context, exec sqlExecer, p access.Policy) error {
	_, err := exec.ExecContext(ctx, `INSERT INTO session_access_policies(session_id,host_id,subject_id,project_id,workspace_id,host_instance,mode,writer_id,recall,inject,capture,touch,updated_at)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?,CURRENT_TIMESTAMP)`,
		p.Identity.SessionID, p.Identity.HostID, p.Identity.SubjectID, p.Identity.ProjectID, p.Identity.WorkspaceID, p.Identity.HostInstance, p.Mode, p.WriterID, p.Recall, p.Inject, p.Capture, p.Touch)
	return err
}

func (s accessStore) Policy(ctx context.Context, sessionID string) (access.Policy, error) {
	row := s.db.QueryRowContext(ctx, `SELECT p.host_id,p.subject_id,p.project_id,p.workspace_id,p.host_instance,p.session_id,p.mode,p.writer_id,p.recall,p.inject,p.capture,p.touch
FROM session_access_policies p JOIN sessions s ON s.id=p.session_id
WHERE p.session_id=? AND s.ended_at IS NULL AND s.agent_id=p.subject_id AND s.project=p.project_id`, sessionID)
	p, err := scanAccessPolicy(row)
	if err != nil {
		return access.Policy{}, fmt.Errorf("storage: read session access policy: %w", err)
	}
	return p, nil
}

func (s accessStore) SavePolicy(ctx context.Context, p access.Policy) error {
	if _, err := access.Resolve(p, access.RequestScope{}); err != nil {
		return fmt.Errorf("storage: invalid access policy: %w", err)
	}
	var agent, project string
	var ended sql.NullTime
	err := s.db.QueryRowContext(ctx, `SELECT agent_id,project,ended_at FROM sessions WHERE id=?`, p.Identity.SessionID).Scan(&agent, &project, &ended)
	if errors.Is(err, sql.ErrNoRows) || ended.Valid || agent != p.Identity.SubjectID || project != p.Identity.ProjectID {
		return fmt.Errorf("storage: session access policy target unavailable: %w", access.ErrDenied)
	}
	if err != nil {
		return fmt.Errorf("storage: verify session access policy target: %w", err)
	}
	result, err := s.db.ExecContext(ctx, `INSERT INTO session_access_policies(session_id,host_id,subject_id,project_id,workspace_id,host_instance,mode,writer_id,recall,inject,capture,touch,updated_at)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?,CURRENT_TIMESTAMP)
ON CONFLICT(session_id) DO UPDATE SET updated_at=CURRENT_TIMESTAMP
WHERE session_access_policies.host_id=excluded.host_id AND session_access_policies.subject_id=excluded.subject_id AND session_access_policies.project_id=excluded.project_id
AND session_access_policies.workspace_id=excluded.workspace_id AND session_access_policies.host_instance=excluded.host_instance AND session_access_policies.mode=excluded.mode
AND session_access_policies.writer_id=excluded.writer_id AND session_access_policies.recall=excluded.recall AND session_access_policies.inject=excluded.inject
AND session_access_policies.capture=excluded.capture AND session_access_policies.touch=excluded.touch`,
		p.Identity.SessionID, p.Identity.HostID, p.Identity.SubjectID, p.Identity.ProjectID, p.Identity.WorkspaceID, p.Identity.HostInstance, p.Mode, p.WriterID, p.Recall, p.Inject, p.Capture, p.Touch)
	if err != nil {
		return fmt.Errorf("storage: save session access policy: %w", err)
	}
	if changed, err := result.RowsAffected(); err != nil {
		return fmt.Errorf("storage: verify session access policy: %w", err)
	} else if changed == 0 {
		return fmt.Errorf("storage: session access policy is immutable: %w", access.ErrDenied)
	}
	return nil
}

func (s accessStore) RevokePolicy(ctx context.Context, sessionID string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM session_access_policies WHERE session_id=?`, sessionID); err != nil {
		return fmt.Errorf("storage: revoke session access policy: %w", err)
	}
	return nil
}
