package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/memory"
)

const globalGrantColumns = `id,observation_id,source_project,author_id,content_hash,audience_subject,applicable_project,application_basis,status,approval_basis,approval_payload_hash,requested_by,approved_by,valid_until,revocation_version,event_key,payload_hash,approval_event_key,revoked_by,revocation_basis,revocation_event_key,revocation_payload_hash,created_at,updated_at`

func scanGlobalGrant(row scanner) (*memory.GlobalGrant, error) {
	var g memory.GlobalGrant
	err := row.Scan(&g.ID, &g.ObservationID, &g.SourceProject, &g.AuthorID, &g.ContentHash, &g.AudienceSubject, &g.ApplicableProject, &g.ApplicationBasis, &g.Status, &g.ApprovalBasis, &g.ApprovalPayloadHash, &g.RequestedBy, &g.ApprovedBy, &g.ValidUntil, &g.RevocationVersion, &g.EventKey, &g.PayloadHash, &g.ApprovalEventKey, &g.RevokedBy, &g.RevocationBasis, &g.RevocationEventKey, &g.RevocationPayloadHash, &g.CreatedAt, &g.UpdatedAt)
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

func sameGlobalGrantApply(a, b *memory.GlobalGrant) bool {
	if a == nil || b == nil {
		return false
	}
	return a.ObservationID == b.ObservationID && a.SourceProject == b.SourceProject &&
		a.AuthorID == b.AuthorID && a.ContentHash == b.ContentHash && a.AudienceSubject == b.AudienceSubject &&
		a.ApplicableProject == b.ApplicableProject && a.ApplicationBasis == b.ApplicationBasis && a.RequestedBy == b.RequestedBy &&
		a.EventKey == b.EventKey && a.PayloadHash == b.PayloadHash &&
		a.ValidUntil.UTC().Truncate(time.Microsecond).Equal(b.ValidUntil.UTC().Truncate(time.Microsecond))
}

func (s *obsStore) globalEventKeyUsedElsewhereTx(ctx context.Context, tx *sql.Tx, eventKey, excludeID string, includeApplication bool) (bool, error) {
	var n int
	query := `SELECT count(*) FROM observation_global_grants WHERE (`
	var args []any
	first := true
	clause := func(expr string, arg any) {
		if !first {
			query += ` OR `
		}
		first = false
		query += expr
		args = append(args, arg)
	}
	if includeApplication {
		clause(`event_key=?`, eventKey)
	}
	clause(`approval_event_key=?`, eventKey)
	clause(`revocation_event_key=?`, eventKey)
	query += `)`
	if excludeID != "" {
		query += ` AND id<>?`
		args = append(args, excludeID)
	}
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		return false, fmt.Errorf("storage: check global event key: %w", err)
	}
	return n > 0, nil
}

func (s *obsStore) ApplyGlobalPublication(ctx context.Context, grant memory.GlobalGrant) (*memory.GlobalGrant, bool, error) {
	if strings.TrimSpace(grant.ID) == "" || strings.TrimSpace(grant.ObservationID) == "" ||
		strings.TrimSpace(grant.SourceProject) == "" || grant.SourceProject == "*" || strings.TrimSpace(grant.AuthorID) == "" ||
		strings.TrimSpace(grant.ContentHash) == "" || strings.TrimSpace(grant.AudienceSubject) == "" ||
		grant.AudienceSubject == "*" || grant.ApplicableProject == "*" ||
		strings.TrimSpace(grant.RequestedBy) == "" || strings.TrimSpace(grant.EventKey) == "" ||
		strings.TrimSpace(grant.PayloadHash) == "" || grant.Status != "pending" || grant.ValidUntil.IsZero() ||
		len(grant.EventKey) > 256 {
		return nil, false, fmt.Errorf("storage: incomplete global grant: %w", memory.ErrInvalidEvolutionInput)
	}
	expectedHash := memory.GlobalPublicationPayloadHash(grant.ObservationID, grant.SourceProject, grant.AuthorID, grant.ContentHash, grant.AudienceSubject, grant.ApplicableProject, grant.RequestedBy, grant.ValidUntil, grant.ApplicationBasis)
	if grant.PayloadHash != expectedHash {
		return nil, false, fmt.Errorf("global grant payload mismatch: %w", memory.ErrConflict)
	}
	if grant.RequestedBy != grant.AuthorID {
		return nil, false, fmt.Errorf("global grant requester must be the author: %w", access.ErrDenied)
	}
	tx, err := startEvolutionWrite(ctx, s.db.DB)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	if s.db.isPostgres() {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "global-grant\x1f"+grant.EventKey); err != nil {
			return nil, false, fmt.Errorf("storage: lock global grant event: %w", err)
		}
	}
	existing, err := scanGlobalGrant(tx.QueryRowContext(ctx, `SELECT `+globalGrantColumns+` FROM observation_global_grants WHERE event_key=?`, grant.EventKey))
	if err == nil {
		if !sameGlobalGrantApply(existing, &grant) {
			return nil, false, fmt.Errorf("global grant event conflict: %w", memory.ErrConflict)
		}
		if err := tx.Commit(); err != nil {
			return nil, false, fmt.Errorf("%w: storage: commit global grant replay: %v", memory.ErrCommitOutcomeUnknown, err)
		}
		return existing, true, nil
	}
	if !errors.Is(err, memory.ErrNotFound) {
		return nil, false, err
	}
	used, err := s.globalEventKeyUsedElsewhereTx(ctx, tx, grant.EventKey, "", false)
	if err != nil {
		return nil, false, err
	}
	if used {
		return nil, false, fmt.Errorf("global grant event key already belongs to another action: %w", memory.ErrConflict)
	}
	// Revalidate the source observation and latest trusted verification inside
	// the same transaction so direct storage inserts cannot publish personal,
	// wildcard, mismatched, ineligible or unverified rows.
	o, err := scanObs(tx.QueryRowContext(ctx, s.db.selectObsSQL()+` WHERE id=? AND scope='project'`, grant.ObservationID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, memory.ErrNotFound) {
			return nil, false, fmt.Errorf("global grant source not found: %w", memory.ErrInvalidEvolutionInput)
		}
		return nil, false, fmt.Errorf("storage: read global grant source: %w", err)
	}
	if o.Scope == memory.ScopePersonal || o.Project == "" || o.Project != grant.SourceProject ||
		o.AgentID != grant.AuthorID || o.ContentHash == "" || o.ContentHash != grant.ContentHash {
		return nil, false, fmt.Errorf("global grant source binding mismatch: %w", access.ErrDenied)
	}
	now := grant.CreatedAt.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if !grant.ValidUntil.After(now) || !memory.SharedKnowledgeType(o.Type) || o.TrustTier != memory.TrustCurated ||
		!o.SourceKind.Valid() || !o.Live(now) || o.ValidFrom.After(now) {
		return nil, false, fmt.Errorf("global grant source is not eligible formal knowledge: %w", memory.ErrInvalidEvolutionInput)
	}
	var verified int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM observation_verifications v WHERE v.observation_id=? AND v.project=? AND v.author_id=? AND v.content_hash=? AND v.decision='approve' AND v.trusted=1 AND v.revision=(SELECT MAX(v2.revision) FROM observation_verifications v2 WHERE v2.observation_id=v.observation_id)`, grant.ObservationID, grant.SourceProject, grant.AuthorID, grant.ContentHash).Scan(&verified); err != nil {
		return nil, false, fmt.Errorf("storage: check global grant source verification: %w", err)
	}
	if verified == 0 {
		return nil, false, fmt.Errorf("global grant source lacks trusted verification: %w", memory.ErrInvalidEvolutionInput)
	}
	// Same source tuple/content version cannot be recreated under a different
	// event key; revoked grants stay revoked until a new content version exists.
	if _, err := scanGlobalGrant(tx.QueryRowContext(ctx, `SELECT `+globalGrantColumns+` FROM observation_global_grants WHERE audience_subject=? AND applicable_project=? AND observation_id=? AND content_hash=?`, grant.AudienceSubject, grant.ApplicableProject, grant.ObservationID, grant.ContentHash)); err == nil {
		return nil, false, fmt.Errorf("global grant already exists: %w", memory.ErrConflict)
	} else if !errors.Is(err, memory.ErrNotFound) {
		return nil, false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO observation_global_grants(`+globalGrantColumns+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		grant.ID, grant.ObservationID, grant.SourceProject, grant.AuthorID, grant.ContentHash, grant.AudienceSubject, grant.ApplicableProject, grant.ApplicationBasis, grant.Status, grant.ApprovalBasis, grant.ApprovalPayloadHash, grant.RequestedBy, grant.ApprovedBy, grant.ValidUntil.UTC(), grant.RevocationVersion, grant.EventKey, grant.PayloadHash, grant.ApprovalEventKey, grant.RevokedBy, grant.RevocationBasis, grant.RevocationEventKey, grant.RevocationPayloadHash, grant.CreatedAt.UTC(), grant.UpdatedAt.UTC()); err != nil {
		if isUniqueViolation(err) {
			return nil, false, fmt.Errorf("global grant already exists or event key reused: %w", memory.ErrConflict)
		}
		return nil, false, fmt.Errorf("storage: insert global grant: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, false, fmt.Errorf("%w: storage: commit global grant: %v", memory.ErrCommitOutcomeUnknown, err)
	}
	out := grant
	return &out, false, nil
}

func (s *obsStore) ApproveGlobalPublication(ctx context.Context, id, approver, basis, eventKey, payloadHash string, at time.Time) (*memory.GlobalGrant, bool, error) {
	if strings.TrimSpace(id) == "" || strings.TrimSpace(approver) == "" || strings.TrimSpace(basis) == "" || strings.TrimSpace(eventKey) == "" || strings.TrimSpace(payloadHash) == "" {
		return nil, false, fmt.Errorf("storage: incomplete global approval: %w", memory.ErrInvalidEvolutionInput)
	}
	expectedHash := memory.GlobalApprovalPayloadHash("global.publication.approve", id, approver, basis, eventKey)
	if payloadHash != expectedHash {
		return nil, false, fmt.Errorf("global approval payload mismatch: %w", memory.ErrConflict)
	}
	tx, err := startEvolutionWrite(ctx, s.db.DB)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	if s.db.isPostgres() {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "global-grant\x1f"+eventKey); err != nil {
			return nil, false, fmt.Errorf("storage: lock global approval event: %w", err)
		}
	}
	row := tx.QueryRowContext(ctx, `SELECT `+globalGrantColumns+` FROM observation_global_grants WHERE id=?`+s.db.forUpdate(), id)
	g, err := scanGlobalGrant(row)
	if err != nil {
		return nil, false, err
	}
	if approver == g.AuthorID || approver == g.RequestedBy {
		return nil, false, fmt.Errorf("global publication self-approval denied: %w", access.ErrDenied)
	}
	if eventKey == g.EventKey {
		return nil, false, fmt.Errorf("global approval event key collides with application action: %w", memory.ErrConflict)
	}
	used, err := s.globalEventKeyUsedElsewhereTx(ctx, tx, eventKey, id, true)
	if err != nil {
		return nil, false, err
	}
	if used {
		return nil, false, fmt.Errorf("global approval event key already belongs to another action: %w", memory.ErrConflict)
	}
	if g.Status == "revoked" {
		return g, false, fmt.Errorf("%w: global grant %s is revoked", memory.ErrGlobalPublicationRevoked, id)
	}
	if g.Status == "approved" {
		if g.ApprovalEventKey == eventKey && g.ApprovedBy == approver && g.ApprovalBasis == basis && g.ApprovalPayloadHash == payloadHash {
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
	if _, err := tx.ExecContext(ctx, `UPDATE observation_global_grants SET status='approved',approval_basis=?,approval_payload_hash=?,approved_by=?,approval_event_key=?,updated_at=? WHERE id=? AND status='pending'`, basis, payloadHash, approver, eventKey, at.UTC(), id); err != nil {
		return nil, false, fmt.Errorf("storage: approve global grant: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, false, fmt.Errorf("storage: commit global approval: %w", err)
	}
	out, err := s.GetGlobalGrant(ctx, id)
	return out, false, err
}

func (s *obsStore) RevokeGlobalPublication(ctx context.Context, id, actor, basis, eventKey, payloadHash string, at time.Time) (*memory.GlobalGrant, bool, error) {
	if strings.TrimSpace(id) == "" || strings.TrimSpace(actor) == "" || strings.TrimSpace(basis) == "" || strings.TrimSpace(eventKey) == "" || strings.TrimSpace(payloadHash) == "" {
		return nil, false, fmt.Errorf("storage: incomplete global revocation: %w", memory.ErrInvalidEvolutionInput)
	}
	expectedHash := memory.GlobalApprovalPayloadHash("global.publication.revoke", id, actor, basis, eventKey)
	if payloadHash != expectedHash {
		return nil, false, fmt.Errorf("global revocation payload mismatch: %w", memory.ErrConflict)
	}
	tx, err := startEvolutionWrite(ctx, s.db.DB)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	if s.db.isPostgres() {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "global-grant\x1f"+eventKey); err != nil {
			return nil, false, fmt.Errorf("storage: lock global revocation event: %w", err)
		}
	}
	g, err := scanGlobalGrant(tx.QueryRowContext(ctx, `SELECT `+globalGrantColumns+` FROM observation_global_grants WHERE id=?`+s.db.forUpdate(), id))
	if err != nil {
		return nil, false, err
	}
	if eventKey == g.EventKey || (g.ApprovalEventKey != "" && eventKey == g.ApprovalEventKey) {
		return nil, false, fmt.Errorf("global revocation event key collides with another action: %w", memory.ErrConflict)
	}
	used, err := s.globalEventKeyUsedElsewhereTx(ctx, tx, eventKey, id, true)
	if err != nil {
		return nil, false, err
	}
	if used {
		return nil, false, fmt.Errorf("global revocation event key already belongs to another action: %w", memory.ErrConflict)
	}
	if g.Status == "revoked" {
		if g.RevokedBy == actor && g.RevocationEventKey == eventKey && g.RevocationBasis == basis && g.RevocationPayloadHash == payloadHash {
			if err := tx.Commit(); err != nil {
				return nil, false, fmt.Errorf("storage: commit global revoke replay: %w", err)
			}
			return g, true, nil
		}
		return nil, false, fmt.Errorf("global grant already revoked by another event: %w", memory.ErrConflict)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE observation_global_grants SET status='revoked',revocation_version=revocation_version+1,revoked_by=?,revocation_basis=?,revocation_event_key=?,revocation_payload_hash=?,updated_at=? WHERE id=? AND status<>'revoked'`, actor, basis, eventKey, payloadHash, at.UTC(), id); err != nil {
		return nil, false, fmt.Errorf("storage: revoke global grant: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, false, fmt.Errorf("storage: commit global revoke: %w", err)
	}
	out, err := s.GetGlobalGrant(ctx, id)
	return out, false, err
}
