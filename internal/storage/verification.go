package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/polyxmedia/mnemos/internal/memory"
)

var _ memory.VerificationStore = (*obsStore)(nil)

const verificationColumns = `
	id, observation_id, project, author_id, reviewer_id, content_hash,
	decision, reason, evidence_ref, event_key, payload_hash, created_at, revision`

func scanVerification(row interface{ Scan(...any) error }) (*memory.VerificationEvent, error) {
	var ev memory.VerificationEvent
	if err := row.Scan(
		&ev.ID, &ev.ObservationID, &ev.Project, &ev.AuthorID, &ev.ReviewerID,
		&ev.ContentHash, &ev.Decision, &ev.Reason, &ev.EvidenceRef,
		&ev.EventKey, &ev.PayloadHash, &ev.CreatedAt, &ev.Revision,
	); err != nil {
		return nil, err
	}
	return &ev, nil
}

func verificationConflict(format string, args ...any) error {
	detail := fmt.Sprintf(format, args...)
	return fmt.Errorf("%w: %s: %w", memory.ErrVerificationConflict, detail, memory.ErrConflict)
}

func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint") ||
		strings.Contains(msg, "duplicate key") ||
		strings.Contains(msg, "sqlite_constraint_unique") ||
		strings.Contains(msg, "23505")
}

// RecordVerification appends one verification decision atomically. Identity of
// retries is scoped by (project, reviewer_id, event_key): same payload replays
// the original event, a different payload conflicts. expected_revision is
// checked under a per-observation transaction lock; only one competing writer
// can claim the next revision. On PostgreSQL advisory xact locks serialize
// both the event key and the observation revision; SQLite serializes writers
// through its immediate write transaction and the unique index is the final
// backstop on both backends.
func (s *obsStore) RecordVerification(ctx context.Context, in memory.VerificationRecord) (*memory.VerificationEvent, bool, error) {
	if in.ObservationID == "" || in.Project == "" || in.AuthorID == "" || in.ReviewerID == "" ||
		in.EventKey == "" || in.ContentHash == "" || in.PayloadHash == "" {
		return nil, false, fmt.Errorf("%w: incomplete verification record", memory.ErrVerificationInvalid)
	}
	switch in.Decision {
	case memory.VerificationApprove, memory.VerificationReject, memory.VerificationRevoke:
	default:
		return nil, false, fmt.Errorf("%w: invalid decision", memory.ErrVerificationInvalid)
	}
	if in.ExpectedRevision < 0 {
		return nil, false, fmt.Errorf("%w: expected_revision must be >= 0", memory.ErrVerificationInvalid)
	}
	tx, err := startEvolutionWrite(ctx, s.db.DB)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	if s.db.isPostgres() {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
			"verification-key\x1f"+in.Project+"\x1f"+in.ReviewerID+"\x1f"+in.EventKey); err != nil {
			return nil, false, fmt.Errorf("storage: lock verification key: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
			"verification-obs\x1f"+in.ObservationID); err != nil {
			return nil, false, fmt.Errorf("storage: lock verification observation: %w", err)
		}
	}
	existing, err := scanVerification(tx.QueryRowContext(ctx,
		`SELECT `+verificationColumns+` FROM observation_verifications WHERE project=? AND reviewer_id=? AND event_key=?`,
		in.Project, in.ReviewerID, in.EventKey))
	if err == nil {
		if existing.PayloadHash != in.PayloadHash {
			return nil, false, verificationConflict("event_key %q reused with different payload", in.EventKey)
		}
		if err := tx.Commit(); err != nil {
			return nil, false, fmt.Errorf("storage: commit verification replay: %w", err)
		}
		return existing, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, false, fmt.Errorf("storage: read verification event key: %w", err)
	}

	var authorID, project, contentHash string
	if err := tx.QueryRowContext(ctx,
		`SELECT agent_id, COALESCE(project,''), COALESCE(content_hash,'') FROM observations WHERE id=?`,
		in.ObservationID).Scan(&authorID, &project, &contentHash); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, memory.ErrNotFound
		}
		return nil, false, fmt.Errorf("storage: read verification target: %w", err)
	}
	if project != in.Project || authorID != in.AuthorID || contentHash != in.ContentHash {
		return nil, false, verificationConflict("verification target changed")
	}
	if in.ReviewerID == authorID {
		return nil, false, memory.ErrVerificationSelfReview
	}
	var current int
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(revision),0) FROM observation_verifications WHERE observation_id=?`,
		in.ObservationID).Scan(&current); err != nil {
		return nil, false, fmt.Errorf("storage: read verification revision: %w", err)
	}
	if in.ExpectedRevision != current {
		return nil, false, verificationConflict("expected_revision=%d current=%d", in.ExpectedRevision, current)
	}
	id := in.ID
	if id == "" {
		id = ulid.Make().String()
	}
	created := in.CreatedAt.UTC()
	if created.IsZero() {
		created = time.Now().UTC()
	}
	created = s.db.normalizeTime(created)
	event := &memory.VerificationEvent{
		ID: id, ObservationID: in.ObservationID, Project: in.Project,
		AuthorID: in.AuthorID, ReviewerID: in.ReviewerID, ContentHash: in.ContentHash,
		Decision: in.Decision, Reason: in.Reason, EvidenceRef: in.EvidenceRef,
		EventKey: in.EventKey, PayloadHash: in.PayloadHash, CreatedAt: created,
		Revision: current + 1,
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO observation_verifications(id,observation_id,project,author_id,reviewer_id,content_hash,decision,reason,evidence_ref,event_key,payload_hash,created_at,revision)
		 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		event.ID, event.ObservationID, event.Project, event.AuthorID, event.ReviewerID,
		event.ContentHash, string(event.Decision), event.Reason, event.EvidenceRef,
		event.EventKey, event.PayloadHash, event.CreatedAt, event.Revision); err != nil {
		if isUniqueViolation(err) {
			return nil, false, verificationConflict("concurrent verification write")
		}
		return nil, false, fmt.Errorf("storage: insert verification event: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, false, fmt.Errorf("storage: commit verification event: %w", err)
	}
	return event, false, nil
}

// ListVerifications returns append-only verification events for one
// observation ordered by revision.
func (s *obsStore) ListVerifications(ctx context.Context, observationID string) ([]memory.VerificationEvent, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+verificationColumns+` FROM observation_verifications WHERE observation_id=? ORDER BY revision ASC`, observationID)
	if err != nil {
		return nil, fmt.Errorf("storage: list verification events: %w", err)
	}
	defer rows.Close()
	out := make([]memory.VerificationEvent, 0)
	for rows.Next() {
		ev, err := scanVerification(rows)
		if err != nil {
			return nil, fmt.Errorf("storage: scan verification event: %w", err)
		}
		out = append(out, *ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: read verification events: %w", err)
	}
	return out, nil
}
