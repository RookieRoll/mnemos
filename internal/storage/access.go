package storage

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/polyxmedia/mnemos/internal/access"
)

// Access returns the persistence adapter for host-authorized session policies.
func (d *DB) Access() access.Repository { return accessStore{db: d.sql} }

type accessStore struct{ db *sql.DB }

func (s accessStore) Policy(ctx context.Context, sessionID string) (access.Policy, error) {
	var p access.Policy
	err := s.db.QueryRowContext(ctx, `SELECT host_id,subject_id,project_id,workspace_id,host_instance,session_id,mode,writer_id,recall,inject,capture FROM session_access_policies WHERE session_id=?`, sessionID).Scan(
		&p.Identity.HostID, &p.Identity.SubjectID, &p.Identity.ProjectID, &p.Identity.WorkspaceID, &p.Identity.HostInstance, &p.Identity.SessionID,
		&p.Mode, &p.WriterID, &p.Recall, &p.Inject, &p.Capture)
	if err != nil {
		return access.Policy{}, fmt.Errorf("storage: read session access policy: %w", err)
	}
	return p, nil
}

func (s accessStore) SavePolicy(ctx context.Context, p access.Policy) error {
	if _, err := access.Resolve(p, access.RequestScope{}); err != nil {
		return fmt.Errorf("storage: invalid access policy: %w", err)
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO session_access_policies(session_id,host_id,subject_id,project_id,workspace_id,host_instance,mode,writer_id,recall,inject,capture,updated_at)
VALUES(?,?,?,?,?,?,?,?,?,?,?,CURRENT_TIMESTAMP)
ON CONFLICT(session_id) DO UPDATE SET host_id=excluded.host_id,subject_id=excluded.subject_id,project_id=excluded.project_id,workspace_id=excluded.workspace_id,host_instance=excluded.host_instance,mode=excluded.mode,writer_id=excluded.writer_id,recall=excluded.recall,inject=excluded.inject,capture=excluded.capture,updated_at=CURRENT_TIMESTAMP`,
		p.Identity.SessionID, p.Identity.HostID, p.Identity.SubjectID, p.Identity.ProjectID, p.Identity.WorkspaceID, p.Identity.HostInstance, p.Mode, p.WriterID, p.Recall, p.Inject, p.Capture)
	if err != nil {
		return fmt.Errorf("storage: save session access policy: %w", err)
	}
	return nil
}
