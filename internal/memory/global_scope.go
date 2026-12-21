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

// ErrGlobalPublicationRevoked means an approval/replay attempted to revive a
// revoked global publication; revocation is terminal for that content version.
var ErrGlobalPublicationRevoked = errors.New("memory: global publication revoked")

// GlobalGrant is an explicit audience-scoped authorization to read one
// verified formal project observation across projects. It never changes the
// original observation or its author/scope.
type GlobalGrant struct {
	ID                 string    `json:"id"`
	ObservationID      string    `json:"observation_id"`
	SourceProject      string    `json:"source_project"`
	AuthorID           string    `json:"author_id"`
	ContentHash        string    `json:"content_hash"`
	AudienceSubject    string    `json:"audience_subject"`
	ApplicableProject  string    `json:"applicable_project"`
	Status             string    `json:"status"`
	ApprovalBasis      string    `json:"approval_basis,omitempty"`
	RequestedBy        string    `json:"requested_by"`
	ApprovedBy         string    `json:"approved_by,omitempty"`
	ValidUntil         time.Time `json:"valid_until"`
	RevocationVersion  int       `json:"revocation_version"`
	EventKey           string    `json:"event_key"`
	PayloadHash        string    `json:"payload_hash,omitempty"`
	ApprovalEventKey   string    `json:"approval_event_key,omitempty"`
	RevocationEventKey string    `json:"revocation_event_key,omitempty"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// GlobalPublicationInput applies to publish the caller's own verified formal
// project record for one explicit audience subject and applicable project
// (empty applicable project = explicit no-project audience).
type GlobalPublicationInput struct {
	ObservationID     string    `json:"observation_id"`
	Project           string    `json:"project,omitempty"`
	AudienceSubject   string    `json:"audience_subject"`
	ApplicableProject string    `json:"applicable_project,omitempty"`
	ValidUntil        time.Time `json:"valid_until"`
	EventKey          string    `json:"event_key"`
	Reason            string    `json:"reason,omitempty"`
}

// GlobalApprovalInput records independent approval/revocation of one grant.
type GlobalApprovalInput struct {
	GrantID  string `json:"grant_id"`
	Basis    string `json:"basis,omitempty"`
	EventKey string `json:"event_key"`
	Reason   string `json:"reason,omitempty"`
}

type GlobalPublicationStore interface {
	ApplyGlobalPublication(ctx context.Context, grant GlobalGrant) (*GlobalGrant, bool, error)
	GetGlobalGrant(ctx context.Context, id string) (*GlobalGrant, error)
	ApproveGlobalPublication(ctx context.Context, id, approver, basis, eventKey, payloadHash string, at time.Time) (*GlobalGrant, bool, error)
	RevokeGlobalPublication(ctx context.Context, id, actor, eventKey, payloadHash string, at time.Time) (*GlobalGrant, bool, error)
	ListGlobalGrants(ctx context.Context) ([]GlobalGrant, error)
}

func globalPayloadHash(v any) string {
	raw, _ := json.Marshal(v)
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}

func validateEventKey(key string) (string, error) {
	key = strings.TrimSpace(key)
	if key == "" || len(key) > 256 {
		return "", fmt.Errorf("memory: event_key must be 1..256 bytes: %w", ErrInvalidEvolutionInput)
	}
	return key, nil
}

func trustedActor(ctx context.Context) (string, error) {
	subject, ok := trustedSubject(ctx)
	if !ok || strings.TrimSpace(subject) == "" {
		return "", fmt.Errorf("%w: trusted subject required", access.ErrDenied)
	}
	return subject, nil
}

// ApplyGlobalPublication creates a pending publication request for the
// caller's own eligible project observation. It never self-approves and never
// exposes personal records. Same-key/same-payload replay returns the current
// row unchanged, so a revoked grant is never restored by replay.
func (s *Service) ApplyGlobalPublication(ctx context.Context, in GlobalPublicationInput) (*GlobalGrant, bool, error) {
	ctx = WithVerificationPolicy(ctx, s.verification)
	actor, err := trustedActor(ctx)
	if err != nil {
		return nil, false, err
	}
	if _, personal := access.PersonalScopeFromContext(ctx); personal {
		return nil, false, fmt.Errorf("memory: personal scope cannot be published to global: %w", access.ErrDenied)
	}
	if strings.TrimSpace(in.ObservationID) == "" || strings.TrimSpace(in.Project) == "" || in.Project == "*" {
		return nil, false, fmt.Errorf("memory: global publication requires observation_id and an explicit project: %w", ErrInvalidEvolutionInput)
	}
	if identity, bound := access.IdentityFromContext(ctx); bound && identity.ProjectID != "" && in.Project != identity.ProjectID {
		return nil, false, fmt.Errorf("memory: global publication project mismatch: %w", access.ErrDenied)
	}
	if fixed, fixedProject, ok := access.FixedScopeFromContext(ctx); ok && fixedProject != "" && (fixed != actor || in.Project != fixedProject) {
		return nil, false, fmt.Errorf("memory: global publication project mismatch: %w", access.ErrDenied)
	}
	key, err := validateEventKey(in.EventKey)
	if err != nil {
		return nil, false, err
	}
	in.AudienceSubject = strings.TrimSpace(in.AudienceSubject)
	in.ApplicableProject = strings.TrimSpace(in.ApplicableProject)
	if in.AudienceSubject == "" || in.AudienceSubject == "*" {
		return nil, false, fmt.Errorf("memory: global publication requires an explicit audience_subject: %w", ErrInvalidEvolutionInput)
	}
	if in.ApplicableProject == "*" {
		return nil, false, fmt.Errorf("memory: wildcard applicable_project is not allowed: %w", ErrInvalidEvolutionInput)
	}
	now := s.clock().UTC()
	if in.ValidUntil.IsZero() || !in.ValidUntil.After(now) {
		return nil, false, fmt.Errorf("memory: global publication requires a future valid_until: %w", ErrInvalidEvolutionInput)
	}
	reader, ok := s.store.(UntrackedGetter)
	if !ok {
		return nil, false, fmt.Errorf("memory: store does not support untracked observation reads")
	}
	o, err := reader.GetUntracked(ctx, in.ObservationID)
	if err != nil {
		return nil, false, err
	}
	if o.Scope == ScopePersonal || o.Project == "" || o.Project == "*" || o.Project != in.Project {
		return nil, false, fmt.Errorf("memory: global publication requires an own formal project observation: %w", access.ErrDenied)
	}
	if o.AgentID != actor {
		return nil, false, fmt.Errorf("memory: global publication author mismatch: %w", access.ErrDenied)
	}
	if !SharedKnowledgeType(o.Type) || o.TrustTier != TrustCurated {
		return nil, false, fmt.Errorf("memory: global publication requires 8-type curated formal knowledge: %w", ErrInvalidEvolutionInput)
	}
	if !o.Live(now) || o.ValidFrom.After(now) {
		return nil, false, fmt.Errorf("memory: global publication requires a currently valid observation: %w", ErrInvalidEvolutionInput)
	}
	if o.VerificationStatus != VerificationStatusApproved || o.VerifiedBy == "" || o.ContentHash == "" {
		return nil, false, fmt.Errorf("memory: global publication requires a trusted verified matching-hash approval: %w", ErrInvalidEvolutionInput)
	}
	store, ok := s.store.(GlobalPublicationStore)
	if !ok {
		return nil, false, fmt.Errorf("memory: store does not support global publications")
	}
	payload := struct {
		ObservationID, Project, AudienceSubject, ApplicableProject string
		ValidUntil                                                 time.Time
	}{in.ObservationID, in.Project, in.AudienceSubject, in.ApplicableProject, in.ValidUntil.UTC()}
	grant := GlobalGrant{
		ObservationID: o.ID, SourceProject: o.Project, AuthorID: o.AgentID,
		ContentHash: o.ContentHash, AudienceSubject: in.AudienceSubject,
		ApplicableProject: in.ApplicableProject, Status: "pending",
		RequestedBy: actor, ValidUntil: in.ValidUntil.UTC(), EventKey: key,
		PayloadHash: globalPayloadHash(payload), CreatedAt: now, UpdatedAt: now,
	}
	grant.ID = newGlobalGrantID()
	return store.ApplyGlobalPublication(ctx, grant)
}

// ApproveGlobalPublication independently approves a pending grant. The
// approver comes only from a trusted host binding, must be configured for the
// source project, and cannot be the author/requester (no self-approval).
func (s *Service) ApproveGlobalPublication(ctx context.Context, in GlobalApprovalInput) (*GlobalGrant, bool, error) {
	approver, err := trustedActor(ctx)
	if err != nil {
		return nil, false, err
	}
	if _, personal := access.PersonalScopeFromContext(ctx); personal {
		return nil, false, fmt.Errorf("memory: personal scope cannot approve global publication: %w", access.ErrDenied)
	}
	id := strings.TrimSpace(in.GrantID)
	key, err := validateEventKey(in.EventKey)
	if err != nil {
		return nil, false, err
	}
	basis := strings.TrimSpace(in.Basis)
	if basis == "" {
		return nil, false, fmt.Errorf("memory: global approval requires approval basis: %w", ErrInvalidEvolutionInput)
	}
	store, ok := s.store.(GlobalPublicationStore)
	if !ok {
		return nil, false, fmt.Errorf("memory: store does not support global publications")
	}
	g, err := store.GetGlobalGrant(ctx, id)
	if err != nil {
		return nil, false, err
	}
	if approver == g.AuthorID || approver == g.RequestedBy {
		return nil, false, fmt.Errorf("memory: global publication self-approval denied: %w", access.ErrDenied)
	}
	if identity, bound := access.IdentityFromContext(ctx); bound && identity.ProjectID != "" && identity.ProjectID != g.SourceProject {
		return nil, false, fmt.Errorf("memory: approver project binding does not match source project: %w", access.ErrDenied)
	}
	if _, fixedProject, fixed := access.FixedScopeFromContext(ctx); fixed && fixedProject != "" && fixedProject != g.SourceProject {
		return nil, false, fmt.Errorf("memory: approver project binding does not match source project: %w", access.ErrDenied)
	}
	if !s.verification.ReviewerAllowed(g.SourceProject, approver) {
		return nil, false, fmt.Errorf("memory: approver is not configured for project %q: %w", g.SourceProject, access.ErrDenied)
	}
	now := s.clock().UTC()
	if g.Status == "pending" {
		reader, ok := s.store.(UntrackedGetter)
		if !ok {
			return nil, false, fmt.Errorf("memory: store does not support untracked observation reads")
		}
		o, err := reader.GetUntracked(ctx, g.ObservationID)
		if err != nil {
			return nil, false, fmt.Errorf("memory: global publication source unavailable: %w", ErrInvalidEvolutionInput)
		}
		if o.Scope == ScopePersonal || o.Project == "" || o.Project == "*" || o.Project != g.SourceProject || o.AgentID != g.AuthorID || o.ContentHash != g.ContentHash {
			return nil, false, fmt.Errorf("memory: global publication source binding changed: %w", ErrInvalidEvolutionInput)
		}
		if !SharedKnowledgeType(o.Type) || o.TrustTier != TrustCurated || !o.Live(now) || o.ValidFrom.After(now) {
			return nil, false, fmt.Errorf("memory: global publication source is no longer eligible: %w", ErrInvalidEvolutionInput)
		}
		if o.VerificationStatus != VerificationStatusApproved || o.VerifiedBy == "" {
			return nil, false, fmt.Errorf("memory: global publication source verification no longer valid: %w", ErrInvalidEvolutionInput)
		}
		if !g.ValidUntil.After(now) {
			return nil, false, fmt.Errorf("memory: global publication grant expiry has passed: %w", ErrInvalidEvolutionInput)
		}
	}
	payloadHash := globalPayloadHash(struct{ ID, Basis, EventKey string }{id, basis, key})
	return store.ApproveGlobalPublication(ctx, id, approver, basis, key, payloadHash, now)
}

// RevokeGlobalPublication revokes a grant. The author or an authorized
// reviewer/approver may revoke; revocation increments revocation_version and is
// terminal, so replaying an old approval/application cannot restore it.
func (s *Service) RevokeGlobalPublication(ctx context.Context, in GlobalApprovalInput) (*GlobalGrant, bool, error) {
	actor, err := trustedActor(ctx)
	if err != nil {
		return nil, false, err
	}
	key, err := validateEventKey(in.EventKey)
	if err != nil {
		return nil, false, err
	}
	store, ok := s.store.(GlobalPublicationStore)
	if !ok {
		return nil, false, fmt.Errorf("memory: store does not support global publications")
	}
	g, err := store.GetGlobalGrant(ctx, strings.TrimSpace(in.GrantID))
	if err != nil {
		return nil, false, err
	}
	if identity, bound := access.IdentityFromContext(ctx); bound && identity.ProjectID != "" && identity.ProjectID != g.SourceProject {
		return nil, false, fmt.Errorf("memory: revoker project binding does not match source project: %w", access.ErrDenied)
	}
	if _, fixedProject, fixed := access.FixedScopeFromContext(ctx); fixed && fixedProject != "" && fixedProject != g.SourceProject {
		return nil, false, fmt.Errorf("memory: revoker project binding does not match source project: %w", access.ErrDenied)
	}
	allowed := actor == g.AuthorID || actor == g.RequestedBy || actor == g.ApprovedBy || s.verification.ReviewerAllowed(g.SourceProject, actor)
	if !allowed {
		return nil, false, fmt.Errorf("memory: global publication revocation denied: %w", access.ErrDenied)
	}
	payloadHash := globalPayloadHash(struct{ ID, EventKey string }{g.ID, key})
	return store.RevokeGlobalPublication(ctx, g.ID, actor, key, payloadHash, s.clock().UTC())
}

func newGlobalGrantID() string {
	return ulid.Make().String()
}

// ListGlobalPublications lists grants visible to an authorized operator,
// author, requester, approver, or configured reviewer for the source project.
func (s *Service) ListGlobalPublications(ctx context.Context) ([]GlobalGrant, error) {
	actor, err := trustedActor(ctx)
	if err != nil {
		return nil, err
	}
	store, ok := s.store.(GlobalPublicationStore)
	if !ok {
		return nil, fmt.Errorf("memory: store does not support global publications")
	}
	all, err := store.ListGlobalGrants(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]GlobalGrant, 0, len(all))
	for _, g := range all {
		if actor == g.AuthorID || actor == g.RequestedBy || actor == g.ApprovedBy || actor == g.AudienceSubject || s.verification.ReviewerAllowed(g.SourceProject, actor) {
			out = append(out, g)
		}
	}
	return out, nil
}
