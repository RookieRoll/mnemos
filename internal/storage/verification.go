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

var (
	_ memory.VerificationStore         = (*obsStore)(nil)
	_ memory.VerificationSnapshotStore = (*obsStore)(nil)
)

const verificationColumns = `
	id, observation_id, project, author_id, reviewer_id, content_hash,
	decision, reason, evidence_ref, event_key, payload_hash, trusted, created_at, revision`

func scanVerification(row interface{ Scan(...any) error }) (*memory.VerificationEvent, error) {
	var ev memory.VerificationEvent
	var trusted int64
	if err := row.Scan(
		&ev.ID, &ev.ObservationID, &ev.Project, &ev.AuthorID, &ev.ReviewerID,
		&ev.ContentHash, &ev.Decision, &ev.Reason, &ev.EvidenceRef,
		&ev.EventKey, &ev.PayloadHash, &trusted, &ev.CreatedAt, &ev.Revision,
	); err != nil {
		return nil, err
	}
	ev.Trusted = trusted != 0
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

func trustedInt(v bool) int64 {
	if v {
		return 1
	}
	return 0
}

// recordLegacyGrantTx records server-side legacy eligibility only for a
// compliant user+curated row written while strict verification is off. It is
// never fed by request timestamps/source claims beyond the stored provenance
// the legacy sharing rule already requires, and it is never imported.
func recordLegacyGrantTx(ctx context.Context, tx *sql.Tx, o *memory.Observation) error {
	if policy, configured := memory.VerificationPolicyConfigured(ctx); configured && policy.RequireForNewSharing {
		return nil
	}
	if o == nil || o.ID == "" || o.Project == "" || o.AgentID == "" ||
		o.SourceKind != memory.SourceUser || o.TrustTier != memory.TrustCurated ||
		!memory.SharedKnowledgeType(o.Type) {
		return nil
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO observation_verification_legacy(observation_id,project,author_id,content_hash,captured_at) VALUES(?,?,?,?,?)`,
		o.ID, o.Project, o.AgentID, o.ContentHash, o.CreatedAt.UTC()); err != nil {
		return fmt.Errorf("storage: record legacy share grant: %w", err)
	}
	return nil
}

// RecordVerification appends one verification decision atomically. Identity of
// retries is scoped by (project, reviewer_id, event_key): same payload replays
// the original event, a different payload conflicts. expected_revision is
// checked under a per-observation transaction lock; only one competing writer
// can claim the next revision. Legacy rows with an empty content_hash are
// backfilled with the shared ContentHash rule inside this transaction, guarded
// by the exact fields read so a concurrent content change conflicts.
func (s *obsStore) RecordVerification(ctx context.Context, in memory.VerificationRecord) (*memory.VerificationEvent, bool, error) {
	if in.ObservationID == "" || in.Project == "" || in.AuthorID == "" || in.ReviewerID == "" ||
		in.EventKey == "" || in.PayloadHash == "" {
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

	var authorID, project, storedHash, title, content, obsType, rationale, structured string
	if err := tx.QueryRowContext(ctx,
		`SELECT agent_id, COALESCE(project,''), COALESCE(content_hash,''), title, content, obs_type,
		        COALESCE(rationale,''), COALESCE(structured,'')
		 FROM observations WHERE id=? AND scope='project'`,
		in.ObservationID).Scan(&authorID, &project, &storedHash, &title, &content, &obsType, &rationale, &structured); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, memory.ErrNotFound
		}
		return nil, false, fmt.Errorf("storage: read verification target: %w", err)
	}
	if project != in.Project || authorID != in.AuthorID {
		return nil, false, verificationConflict("verification target changed")
	}
	contentHash := storedHash
	if contentHash == "" {
		contentHash = memory.ContentHash(memory.ObsType(obsType), title, content, rationale, structured)
		if in.ContentHash != "" && in.ContentHash != contentHash {
			return nil, false, verificationConflict("verification target changed")
		}
		// Backfill only while the row still has no hash and the exact fields
		// observed above are unchanged; a concurrent content edit yields 0 rows
		// and conflicts instead of blessing changed content.
		res, err := tx.ExecContext(ctx,
			`UPDATE observations SET content_hash=?
			 WHERE id=? AND scope='project' AND (content_hash IS NULL OR content_hash='')
			   AND title=? AND content=? AND obs_type=?
			   AND COALESCE(rationale,'')=? AND COALESCE(structured,'')=?`,
			contentHash, in.ObservationID, title, content, obsType, rationale, structured)
		if err != nil {
			return nil, false, fmt.Errorf("storage: backfill verification content hash: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return nil, false, verificationConflict("verification target changed")
		}
	} else if in.ContentHash != "" && in.ContentHash != contentHash {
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
		AuthorID: in.AuthorID, ReviewerID: in.ReviewerID, ContentHash: contentHash,
		Decision: in.Decision, Reason: in.Reason, EvidenceRef: in.EvidenceRef,
		EventKey: in.EventKey, PayloadHash: in.PayloadHash, Trusted: in.Trusted,
		CreatedAt: created, Revision: current + 1,
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO observation_verifications(id,observation_id,project,author_id,reviewer_id,content_hash,decision,reason,evidence_ref,event_key,payload_hash,trusted,created_at,revision)
		 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		event.ID, event.ObservationID, event.Project, event.AuthorID, event.ReviewerID,
		event.ContentHash, string(event.Decision), event.Reason, event.EvidenceRef,
		event.EventKey, event.PayloadHash, trustedInt(event.Trusted), event.CreatedAt, event.Revision); err != nil {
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

// ExportVerificationEvents returns append-only verification history ordered
// for deterministic snapshot dumps. Legacy eligibility markers are server
// policy state and are deliberately excluded.
func (s *obsStore) ExportVerificationEvents(ctx context.Context) ([]memory.VerificationEvent, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+verificationColumns+` FROM observation_verifications ORDER BY observation_id ASC, revision ASC`)
	if err != nil {
		return nil, fmt.Errorf("storage: export verification events: %w", err)
	}
	defer rows.Close()
	out := make([]memory.VerificationEvent, 0)
	for rows.Next() {
		ev, err := scanVerification(rows)
		if err != nil {
			return nil, fmt.Errorf("storage: scan exported verification event: %w", err)
		}
		out = append(out, *ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: drain exported verification events: %w", err)
	}
	return out, nil
}

func sameVerificationHistory(a, b memory.VerificationEvent) bool {
	return a.ID == b.ID && a.ObservationID == b.ObservationID && a.Project == b.Project &&
		a.AuthorID == b.AuthorID && a.ReviewerID == b.ReviewerID && a.ContentHash == b.ContentHash &&
		a.Decision == b.Decision && a.Reason == b.Reason && a.EvidenceRef == b.EvidenceRef &&
		a.EventKey == b.EventKey && a.PayloadHash == b.PayloadHash && a.Revision == b.Revision &&
		a.CreatedAt.Equal(b.CreatedAt)
}

// RestoreVerificationEvents imports append-only history idempotently while
// forcing trusted=0: a snapshot or old dump can preserve reject/revoke history
// and audit rows, but can never self-grant a trusted approval. Existing local
// trusted events are preserved; exact repeats skip, differing identities
// conflict.
func (s *obsStore) RestoreVerificationEvents(ctx context.Context, events []memory.VerificationEvent) (int, error) {
	if len(events) == 0 {
		return 0, nil
	}
	tx, err := startEvolutionWrite(ctx, s.db.DB)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	inserted, err := restoreVerificationEventsTx(ctx, tx, s.db, events)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("storage: commit snapshot verification events: %w", err)
	}
	return inserted, nil
}

// restoreVerificationEventsTx validates and inserts snapshot verification
// events into the caller's transaction, always forcing trusted=0.
func restoreVerificationEventsTx(ctx context.Context, tx *sql.Tx, d *dbHandle, events []memory.VerificationEvent) (int, error) {
	inserted := 0
	for _, raw := range events {
		ev := raw
		if ev.ID == "" || ev.ObservationID == "" || ev.Project == "" || ev.AuthorID == "" ||
			ev.ReviewerID == "" || ev.ContentHash == "" || ev.EventKey == "" || ev.PayloadHash == "" ||
			ev.Revision <= 0 || ev.CreatedAt.IsZero() {
			return 0, fmt.Errorf("%w: invalid snapshot verification event", memory.ErrVerificationInvalid)
		}
		ev.CreatedAt = d.normalizeTime(ev.CreatedAt.UTC())
		if ev.Decision != memory.VerificationApprove && ev.Decision != memory.VerificationReject && ev.Decision != memory.VerificationRevoke {
			return 0, fmt.Errorf("%w: invalid snapshot verification decision", memory.ErrVerificationInvalid)
		}
		existing, err := scanVerification(tx.QueryRowContext(ctx,
			`SELECT `+verificationColumns+` FROM observation_verifications WHERE id=?`, ev.ID))
		if err == nil {
			if !sameVerificationHistory(*existing, ev) {
				return 0, verificationConflict("snapshot verification event %q conflicts with existing history", ev.ID)
			}
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("storage: read snapshot verification id: %w", err)
		}
		existing, err = scanVerification(tx.QueryRowContext(ctx,
			`SELECT `+verificationColumns+` FROM observation_verifications WHERE project=? AND reviewer_id=? AND event_key=?`,
			ev.Project, ev.ReviewerID, ev.EventKey))
		if err == nil {
			if !sameVerificationHistory(*existing, ev) {
				return 0, verificationConflict("snapshot verification event key %q conflicts with existing history", ev.EventKey)
			}
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("storage: read snapshot verification event key: %w", err)
		}
		existing, err = scanVerification(tx.QueryRowContext(ctx,
			`SELECT `+verificationColumns+` FROM observation_verifications WHERE observation_id=? AND revision=?`,
			ev.ObservationID, ev.Revision))
		if err == nil {
			if !sameVerificationHistory(*existing, ev) {
				return 0, verificationConflict("snapshot verification revision conflicts with existing history")
			}
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("storage: read snapshot verification revision: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO observation_verifications(id,observation_id,project,author_id,reviewer_id,content_hash,decision,reason,evidence_ref,event_key,payload_hash,trusted,created_at,revision)
			 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			ev.ID, ev.ObservationID, ev.Project, ev.AuthorID, ev.ReviewerID, ev.ContentHash,
			string(ev.Decision), ev.Reason, ev.EvidenceRef, ev.EventKey, ev.PayloadHash,
			trustedInt(false), ev.CreatedAt, ev.Revision); err != nil {
			if isUniqueViolation(err) {
				return 0, verificationConflict("snapshot verification event conflicts with existing history")
			}
			return 0, fmt.Errorf("storage: insert snapshot verification event: %w", err)
		}
		inserted++
	}
	return inserted, nil
}
