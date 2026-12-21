package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/polyxmedia/mnemos/internal/memory"
)

const globalGrantColumns = `id,observation_id,source_project,author_id,content_hash,audience_subject,applicable_project,status,approval_basis,requested_by,approved_by,valid_until,revocation_version,event_key,payload_hash,approval_event_key,revocation_event_key,created_at,updated_at`

func scanGlobalGrant(row scanner) (*memory.GlobalGrant, error) {
	var g memory.GlobalGrant
	err := row.Scan(&g.ID, &g.ObservationID, &g.SourceProject, &g.AuthorID, &g.ContentHash, &g.AudienceSubject, &g.ApplicableProject, &g.Status, &g.ApprovalBasis, &g.RequestedBy, &g.ApprovedBy, &g.ValidUntil, &g.RevocationVersion, &g.EventKey, &g.PayloadHash, &g.ApprovalEventKey, &g.RevocationEventKey, &g.CreatedAt, &g.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, memory.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("storage: scan global grant: %w", err)
	}
	return &g, nil
}

func (s *obsStore) GetGlobalGrant(ctx context.Context, id string) (*memory.GlobalGrant, error) {
	return scanGlobalGrant(s.db.QueryRowContext(ctx, `SELECT `+globalGrantColumns+` FROM observation_global_grants WHERE id=?`, id))
}

func (s *obsStore) ListGlobalGrants(ctx context.Context) ([]memory.GlobalGrant, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+globalGrantColumns+` FROM observation_global_grants ORDER BY created_at ASC, id ASC`)
	if err != nil {
		return nil, fmt.Errorf("storage: list global grants: %w", err)
	}
	defer rows.Close()
	var out []memory.GlobalGrant
	for rows.Next() {
		g, err := scanGlobalGrant(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *g)
	}
	return out, rows.Err()
}

func (s *obsStore) ApplyGlobalPublication(ctx context.Context, grant memory.GlobalGrant) (*memory.GlobalGrant, bool, error) {
	tx, err := startEvolutionWrite(ctx, s.db.DB)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	if s.db.isPostgres() {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "global-grant\x1f"+grant.RequestedBy+"\x1f"+grant.EventKey); err != nil {
			return nil, false, fmt.Errorf("storage: lock global grant event: %w", err)
		}
	}
	existing, err := scanGlobalGrant(tx.QueryRowContext(ctx, `SELECT `+globalGrantColumns+` FROM observation_global_grants WHERE requested_by=? AND event_key=?`, grant.RequestedBy, grant.EventKey))
	if err == nil {
		if existing.PayloadHash != grant.PayloadHash {
			return nil, false, fmt.Errorf("global grant event conflict: %w", memory.ErrConflict)
		}
		if err := tx.Commit(); err != nil {
			return nil, false, fmt.Errorf("storage: commit global grant replay: %w", err)
		}
		return existing, true, nil
	}
	if !errors.Is(err, memory.ErrNotFound) {
		return nil, false, err
	}
	// Same source tuple/content version cannot be recreated under a different
	// event key; revoked grants stay revoked until a new content version exists.
	if _, err := scanGlobalGrant(tx.QueryRowContext(ctx, `SELECT `+globalGrantColumns+` FROM observation_global_grants WHERE audience_subject=? AND applicable_project=? AND observation_id=? AND content_hash=?`, grant.AudienceSubject, grant.ApplicableProject, grant.ObservationID, grant.ContentHash)); err == nil {
		return nil, false, fmt.Errorf("global grant already exists: %w", memory.ErrConflict)
	} else if !errors.Is(err, memory.ErrNotFound) {
		return nil, false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO observation_global_grants(`+globalGrantColumns+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		grant.ID, grant.ObservationID, grant.SourceProject, grant.AuthorID, grant.ContentHash, grant.AudienceSubject, grant.ApplicableProject, grant.Status, grant.ApprovalBasis, grant.RequestedBy, grant.ApprovedBy, grant.ValidUntil.UTC(), grant.RevocationVersion, grant.EventKey, grant.PayloadHash, grant.ApprovalEventKey, grant.RevocationEventKey, grant.CreatedAt.UTC(), grant.UpdatedAt.UTC()); err != nil {
		return nil, false, fmt.Errorf("storage: insert global grant: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, false, fmt.Errorf("storage: commit global grant: %w", err)
	}
	out := grant
	return &out, false, nil
}

func (s *obsStore) ApproveGlobalPublication(ctx context.Context, id, approver, basis, eventKey, payloadHash string, at time.Time) (*memory.GlobalGrant, bool, error) {
	tx, err := startEvolutionWrite(ctx, s.db.DB)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	row := tx.QueryRowContext(ctx, `SELECT `+globalGrantColumns+` FROM observation_global_grants WHERE id=?`+s.db.forUpdate(), id)
	g, err := scanGlobalGrant(row)
	if err != nil {
		return nil, false, err
	}
	if g.Status == "revoked" {
		return g, false, fmt.Errorf("%w: global grant %s is revoked", memory.ErrGlobalPublicationRevoked, id)
	}
	if g.Status == "approved" {
		if g.ApprovalEventKey == eventKey && g.ApprovedBy == approver && g.ApprovalBasis == basis {
			if err := tx.Commit(); err != nil {
				return nil, false, fmt.Errorf("storage: commit global approval replay: %w", err)
			}
			return g, true, nil
		}
		return nil, false, fmt.Errorf("global grant already approved: %w", memory.ErrConflict)
	}
	if g.Status != "pending" {
		return nil, false, fmt.Errorf("global grant not approvable: %w", memory.ErrConflict)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE observation_global_grants SET status='approved',approval_basis=?,approved_by=?,approval_event_key=?,updated_at=? WHERE id=? AND status='pending'`, basis, approver, eventKey, at.UTC(), id); err != nil {
		return nil, false, fmt.Errorf("storage: approve global grant: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, false, fmt.Errorf("storage: commit global approval: %w", err)
	}
	out, err := s.GetGlobalGrant(ctx, id)
	return out, false, err
}

func (s *obsStore) RevokeGlobalPublication(ctx context.Context, id, actor, eventKey, payloadHash string, at time.Time) (*memory.GlobalGrant, bool, error) {
	tx, err := startEvolutionWrite(ctx, s.db.DB)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	g, err := scanGlobalGrant(tx.QueryRowContext(ctx, `SELECT `+globalGrantColumns+` FROM observation_global_grants WHERE id=?`+s.db.forUpdate(), id))
	if err != nil {
		return nil, false, err
	}
	if g.Status == "revoked" {
		if err := tx.Commit(); err != nil {
			return nil, false, fmt.Errorf("storage: commit global revoke replay: %w", err)
		}
		return g, true, nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE observation_global_grants SET status='revoked',revocation_version=revocation_version+1,revocation_event_key=?,updated_at=? WHERE id=?`, eventKey, at.UTC(), id); err != nil {
		return nil, false, fmt.Errorf("storage: revoke global grant: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, false, fmt.Errorf("storage: commit global revoke: %w", err)
	}
	out, err := s.GetGlobalGrant(ctx, id)
	return out, false, err
}
