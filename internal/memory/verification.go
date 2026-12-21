package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/polyxmedia/mnemos/internal/access"
)

// VerificationDecision is one append-only verification event decision.
type VerificationDecision string

const (
	VerificationApprove VerificationDecision = "approve"
	VerificationReject  VerificationDecision = "reject"
	VerificationRevoke  VerificationDecision = "revoke"
)

// VerificationStatus values appear on observations and read results.
const (
	VerificationStatusApproved = "approved"
	VerificationStatusRejected = "rejected"
	VerificationStatusRevoked  = "revoked"
	VerificationStatusStale    = "stale"
)

var (
	// ErrVerificationDisabled refuses verification writes while [verification].enabled is false.
	ErrVerificationDisabled = errors.New("memory: verification is disabled")
	// ErrVerificationUnauthorized refuses reviewers outside the configured project allowlist.
	ErrVerificationUnauthorized = errors.New("memory: verification unauthorized")
	// ErrVerificationSelfReview refuses reviewer_id == author_id.
	ErrVerificationSelfReview = errors.New("memory: verification self-review denied")
	// ErrVerificationConflict covers stale expected_revision and event-key payload conflicts.
	ErrVerificationConflict = errors.New("memory: verification conflict")
	// ErrVerificationInvalid covers malformed verification input.
	ErrVerificationInvalid = errors.New("memory: invalid verification input")
)

// VerificationConfig is the in-process policy copied from [verification].
type VerificationConfig struct {
	Enabled              bool
	RequireForNewSharing bool
	Reviewers            map[string][]string
}

// ReviewerAllowed reports whether reviewer is explicitly configured for project.
func (c VerificationConfig) ReviewerAllowed(project, reviewer string) bool {
	for _, allowed := range c.Reviewers[project] {
		if allowed == reviewer {
			return true
		}
	}
	return false
}

type verificationPolicyKey struct{}

// WithVerificationPolicy carries the strict sharing policy into storage query
// builders without coupling storage to application configuration loading.
func WithVerificationPolicy(ctx context.Context, cfg VerificationConfig) context.Context {
	return context.WithValue(ctx, verificationPolicyKey{}, cfg)
}

// VerificationPolicyFromContext returns the strict sharing policy on ctx, or
// the legacy-compatible zero policy when absent.
func VerificationPolicyFromContext(ctx context.Context) VerificationConfig {
	if cfg, ok := ctx.Value(verificationPolicyKey{}).(VerificationConfig); ok {
		return cfg
	}
	return VerificationConfig{}
}

// VerificationRecord is the validated write payload handed to the store.
type VerificationRecord struct {
	ID               string
	ObservationID    string
	Project          string
	AuthorID         string
	ReviewerID       string
	ContentHash      string
	Decision         VerificationDecision
	Reason           string
	EvidenceRef      string
	EventKey         string
	PayloadHash      string
	CreatedAt        time.Time
	ExpectedRevision int
}

// VerificationEvent is one persisted append-only verification row.
type VerificationEvent struct {
	ID            string               `json:"id"`
	ObservationID string               `json:"observation_id"`
	Project       string               `json:"project"`
	AuthorID      string               `json:"author_id"`
	ReviewerID    string               `json:"reviewer_id"`
	ContentHash   string               `json:"content_hash"`
	Decision      VerificationDecision `json:"decision"`
	Reason        string               `json:"reason,omitempty"`
	EvidenceRef   string               `json:"evidence_ref,omitempty"`
	EventKey      string               `json:"event_key"`
	PayloadHash   string               `json:"payload_hash"`
	CreatedAt     time.Time            `json:"created_at"`
	Revision      int                  `json:"revision"`
}

// VerifyInput is the restricted verification command/service input.
type VerifyInput struct {
	ObservationID    string               `json:"observation_id"`
	Project          string               `json:"project"`
	ReviewerID       string               `json:"reviewer_id,omitempty"`
	Decision         VerificationDecision `json:"decision"`
	Reason           string               `json:"reason,omitempty"`
	EvidenceRef      string               `json:"evidence_ref,omitempty"`
	EventKey         string               `json:"event_key"`
	ExpectedRevision int                  `json:"expected_revision"`
}

// VerifyResult returns the recorded/replayed event and the updated observation.
type VerifyResult struct {
	Event              *VerificationEvent `json:"event"`
	Replayed           bool               `json:"replayed"`
	Observation        *Observation       `json:"observation,omitempty"`
	VerificationStatus string             `json:"verification_status,omitempty"`
	VerifiedBy         string             `json:"verified_by,omitempty"`
}

// VerificationStore is the append-only persistence surface implemented by the
// observation store. Event-key replay/conflict and revision locking happen
// inside one storage transaction.
type VerificationStore interface {
	RecordVerification(ctx context.Context, in VerificationRecord) (*VerificationEvent, bool, error)
	ListVerifications(ctx context.Context, observationID string) ([]VerificationEvent, error)
}

func verificationPayloadHash(in VerificationRecord) string {
	payload := struct {
		ObservationID    string               `json:"observation_id"`
		Project          string               `json:"project"`
		AuthorID         string               `json:"author_id"`
		ReviewerID       string               `json:"reviewer_id"`
		ContentHash      string               `json:"content_hash"`
		Decision         VerificationDecision `json:"decision"`
		Reason           string               `json:"reason"`
		EvidenceRef      string               `json:"evidence_ref"`
		ExpectedRevision int                  `json:"expected_revision"`
	}{
		ObservationID: in.ObservationID, Project: in.Project, AuthorID: in.AuthorID,
		ReviewerID: in.ReviewerID, ContentHash: in.ContentHash, Decision: in.Decision,
		Reason: in.Reason, EvidenceRef: in.EvidenceRef, ExpectedRevision: in.ExpectedRevision,
	}
	encoded, _ := json.Marshal(payload)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// VerifyObservation records an independent verification decision through the
// configured project reviewer allowlist. It never mutates the observation's
// source_kind, trust_tier, or author identity.
func (s *Service) VerifyObservation(ctx context.Context, in VerifyInput) (*VerifyResult, error) {
	if !s.verification.Enabled {
		return nil, ErrVerificationDisabled
	}
	in.ObservationID = strings.TrimSpace(in.ObservationID)
	in.Project = strings.TrimSpace(in.Project)
	in.ReviewerID = strings.TrimSpace(in.ReviewerID)
	in.Reason = strings.TrimSpace(in.Reason)
	in.EvidenceRef = strings.TrimSpace(in.EvidenceRef)
	in.EventKey = strings.TrimSpace(in.EventKey)
	if in.ObservationID == "" || len(in.ObservationID) > 256 {
		return nil, fmt.Errorf("%w: observation_id is required", ErrVerificationInvalid)
	}
	if in.EventKey == "" || len(in.EventKey) > 256 {
		return nil, fmt.Errorf("%w: event_key must be 1..256 bytes", ErrVerificationInvalid)
	}
	if len(in.Reason) > 4096 {
		return nil, fmt.Errorf("%w: reason exceeds 4096 bytes", ErrVerificationInvalid)
	}
	if len(in.EvidenceRef) > 2048 {
		return nil, fmt.Errorf("%w: evidence_ref exceeds 2048 bytes", ErrVerificationInvalid)
	}
	if in.ExpectedRevision < 0 {
		return nil, fmt.Errorf("%w: expected_revision must be >= 0", ErrVerificationInvalid)
	}
	switch in.Decision {
	case VerificationApprove, VerificationReject, VerificationRevoke:
	default:
		return nil, fmt.Errorf("%w: decision must be approve, reject or revoke", ErrVerificationInvalid)
	}

	reviewer := in.ReviewerID
	boundProject := ""
	if identity, ok := access.IdentityFromContext(ctx); ok && identity.SubjectID != "" {
		if reviewer != "" && reviewer != identity.SubjectID {
			return nil, fmt.Errorf("%w: %w", ErrVerificationUnauthorized, access.ErrDenied)
		}
		if identity.ProjectID != "" {
			boundProject = identity.ProjectID
			if in.Project != "" && in.Project != boundProject {
				return nil, fmt.Errorf("%w: %w", ErrVerificationUnauthorized, access.ErrDenied)
			}
		}
		reviewer = identity.SubjectID
	}
	if fixedAgent, fixedProject, ok := access.FixedScopeFromContext(ctx); ok {
		if fixedAgent != "" {
			if reviewer != "" && reviewer != fixedAgent {
				return nil, fmt.Errorf("%w: %w", ErrVerificationUnauthorized, access.ErrDenied)
			}
			reviewer = fixedAgent
		}
		if fixedProject != "" {
			boundProject = fixedProject
			if in.Project != "" && in.Project != fixedProject {
				return nil, fmt.Errorf("%w: %w", ErrVerificationUnauthorized, access.ErrDenied)
			}
		}
	}
	if reviewer == "" {
		return nil, fmt.Errorf("%w: reviewer_id is required", ErrVerificationUnauthorized)
	}

	reader, ok := s.store.(UntrackedGetter)
	if !ok {
		return nil, fmt.Errorf("memory: verification requires untracked observation reads")
	}
	o, err := reader.GetUntracked(ctx, in.ObservationID)
	if err != nil {
		return nil, err
	}
	if in.Project == "" {
		in.Project = o.Project
	}
	if in.Project != o.Project || (boundProject != "" && o.Project != boundProject) {
		return nil, fmt.Errorf("%w: project mismatch", ErrVerificationUnauthorized)
	}
	if reviewer == o.AgentID {
		return nil, ErrVerificationSelfReview
	}
	if !s.verification.ReviewerAllowed(o.Project, reviewer) {
		return nil, fmt.Errorf("%w: reviewer is not configured for project %q", ErrVerificationUnauthorized, o.Project)
	}

	contentHash := o.ContentHash
	if contentHash == "" {
		contentHash = hashContent(o.Type, o.Title, o.Content, o.Rationale, o.Structured)
	}
	record := VerificationRecord{
		ID:               ulid.Make().String(),
		ObservationID:    o.ID,
		Project:          o.Project,
		AuthorID:         o.AgentID,
		ReviewerID:       reviewer,
		ContentHash:      contentHash,
		Decision:         in.Decision,
		Reason:           in.Reason,
		EvidenceRef:      in.EvidenceRef,
		EventKey:         in.EventKey,
		CreatedAt:        s.clock().UTC(),
		ExpectedRevision: in.ExpectedRevision,
	}
	record.PayloadHash = verificationPayloadHash(record)
	store, ok := s.store.(VerificationStore)
	if !ok {
		return nil, fmt.Errorf("memory: store does not support observation verification")
	}
	event, replayed, err := store.RecordVerification(ctx, record)
	if err != nil {
		return nil, err
	}
	result := &VerifyResult{Event: event, Replayed: replayed}
	if current, err := reader.GetUntracked(ctx, o.ID); err == nil {
		result.Observation = current
		result.VerificationStatus = current.VerificationStatus
		result.VerifiedBy = current.VerifiedBy
	}
	return result, nil
}

// Verify is a short alias for VerifyObservation.
func (s *Service) Verify(ctx context.Context, in VerifyInput) (*VerifyResult, error) {
	return s.VerifyObservation(ctx, in)
}

// ListVerifications returns all append-only verification events for one
// observation in revision order.
func (s *Service) ListVerifications(ctx context.Context, observationID string) ([]VerificationEvent, error) {
	store, ok := s.store.(VerificationStore)
	if !ok {
		return nil, fmt.Errorf("memory: store does not support observation verification")
	}
	return store.ListVerifications(ctx, observationID)
}

// VerificationEnabled reports whether [verification].enabled is on.
func (s *Service) VerificationEnabled() bool { return s.verification.Enabled }

// RequireVerificationForNewSharing reports whether strict verification-gated
// sharing is active.
func (s *Service) RequireVerificationForNewSharing() bool {
	return s.verification.RequireForNewSharing
}
