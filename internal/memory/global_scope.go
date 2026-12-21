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

// GlobalPublicationConfig is the independent authorization policy for global
// publication approval, revocation, and listing. It is never derived from the
// verification reviewer allowlist.
type GlobalPublicationConfig struct {
	Enabled   bool
	Approvers map[string][]string
}

// ApproverAllowed reports whether actor is explicitly configured as a global
// publication approver for project while the feature is enabled.
func (c GlobalPublicationConfig) ApproverAllowed(project, actor string) bool {
	if !c.Enabled || strings.TrimSpace(actor) == "" {
		return false
	}
	for _, allowed := range c.Approvers[project] {
		if allowed == actor {
			return true
		}
	}
	return false
}

// HasApprovers reports whether at least one project approver is configured.
func (c GlobalPublicationConfig) HasApprovers() bool {
	if !c.Enabled {
		return false
	}
	for _, ids := range c.Approvers {
		if len(ids) > 0 {
			return true
		}
	}
	return false
}

// ProjectHasApprovers reports whether the source project has at least one
// independently configured publication approver.
func (c GlobalPublicationConfig) ProjectHasApprovers(project string) bool {
	if !c.Enabled || strings.TrimSpace(project) == "" {
		return false
	}
	return len(c.Approvers[project]) > 0
}

// GlobalGrant is an explicit audience-scoped authorization to read one
// verified formal project observation across projects. It never changes the
// original observation or its author/scope.
type GlobalGrant struct {
	ID                    string    `json:"id"`
	ObservationID         string    `json:"observation_id"`
	SourceProject         string    `json:"source_project"`
	AuthorID              string    `json:"author_id"`
	ContentHash           string    `json:"content_hash"`
	AudienceSubject       string    `json:"audience_subject"`
	ApplicableProject     string    `json:"applicable_project"`
	ApplicationBasis      string    `json:"application_basis,omitempty"`
	Status                string    `json:"status"`
	ApprovalBasis         string    `json:"approval_basis,omitempty"`
	ApprovalPayloadHash   string    `json:"approval_payload_hash,omitempty"`
	RequestedBy           string    `json:"requested_by"`
	ApprovedBy            string    `json:"approved_by,omitempty"`
	ValidUntil            time.Time `json:"valid_until"`
	RevocationVersion     int       `json:"revocation_version"`
	EventKey              string    `json:"event_key"`
	PayloadHash           string    `json:"payload_hash,omitempty"`
	ApprovalEventKey      string    `json:"approval_event_key,omitempty"`
	RevokedBy             string    `json:"revoked_by,omitempty"`
	RevocationBasis       string    `json:"revocation_basis,omitempty"`
	RevocationEventKey    string    `json:"revocation_event_key,omitempty"`
	RevocationPayloadHash string    `json:"revocation_payload_hash,omitempty"`
	CreatedAt             time.Time `json:"created_at"`
	UpdatedAt             time.Time `json:"updated_at"`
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
	Project  string `json:"project,omitempty"`
	Basis    string `json:"basis,omitempty"`
	EventKey string `json:"event_key"`
	Reason   string `json:"reason,omitempty"`
}

type GlobalPublicationStore interface {
	ApplyGlobalPublication(ctx context.Context, grant GlobalGrant) (*GlobalGrant, bool, error)
	GetGlobalGrant(ctx context.Context, id string) (*GlobalGrant, error)
	ApproveGlobalPublication(ctx context.Context, id, approver, basis, eventKey, payloadHash string, at time.Time) (*GlobalGrant, bool, error)
	RevokeGlobalPublication(ctx context.Context, id, actor, basis, eventKey, payloadHash string, at time.Time) (*GlobalGrant, bool, error)
	ListGlobalGrants(ctx context.Context) ([]GlobalGrant, error)
}

func globalPayloadHash(v any) string {
	raw, _ := json.Marshal(v)
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}

// GlobalPublicationPayloadHash is the canonical application payload digest
// persisted and re-validated by storage for actor/action/object/key binding,
// including the application basis so same-key reason edits conflict.
func GlobalPublicationPayloadHash(observationID, sourceProject, authorID, contentHash, audienceSubject, applicableProject, requestedBy string, validUntil time.Time, applicationBasis string) string {
	return globalPayloadHash(struct {
		Action, ObservationID, SourceProject, AuthorID, ContentHash string
		AudienceSubject, ApplicableProject, RequestedBy             string
		ValidUntil                                                  time.Time
		ApplicationBasis                                            string
	}{"global.publication.apply", observationID, sourceProject, authorID, contentHash, audienceSubject, applicableProject, requestedBy, validUntil.UTC(), applicationBasis})
}

// GlobalApprovalPayloadHash is the canonical approval/revocation payload digest.
func GlobalApprovalPayloadHash(action, grantID, actor, basis, eventKey string) string {
	return globalPayloadHash(struct {
		Action, GrantID, Actor, Basis, EventKey string
	}{action, grantID, actor, basis, eventKey})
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

// actorBoundProject requires an explicit trusted project binding for approval,
// revocation, and listing operations.
func actorBoundProject(ctx context.Context) (string, error) {
	project := ""
	bound := false
	if identity, ok := access.IdentityFromContext(ctx); ok {
		if strings.TrimSpace(identity.ProjectID) == "" {
			return "", fmt.Errorf("%w: trusted project binding required", access.ErrDenied)
		}
		project, bound = identity.ProjectID, true
	}
	if _, fixedProject, ok := access.FixedScopeFromContext(ctx); ok {
		if strings.TrimSpace(fixedProject) == "" {
			return "", fmt.Errorf("%w: trusted project binding required", access.ErrDenied)
		}
		if bound && fixedProject != project {
			return "", fmt.Errorf("%w: conflicting trusted project bindings", access.ErrDenied)
		}
		project, bound = fixedProject, true
	}
	if !bound || strings.TrimSpace(project) == "" {
		return "", fmt.Errorf("%w: trusted project binding required", access.ErrDenied)
	}
	return project, nil
}

// ApplyGlobalPublication creates a pending publication request for the
// caller's own eligible project observation. It never self-approves and never
// exposes personal records. Same-key/same-payload replay returns the current
// row unchanged, so a revoked grant is never restored by replay.
func (s *Service) ApplyGlobalPublication(ctx context.Context, in GlobalPublicationInput) (grantResult *GlobalGrant, replayedResult bool, applyErr error) {
	if s.writeStats != nil {
		s.writeStats.publicationRequest()
		defer func() {
			s.writeStats.publicationOutcome(replayedResult, applyErr)
		}()
	}
	ctx = WithVerificationPolicy(ctx, s.verification)
	actor, err := trustedActor(ctx)
	if err != nil {
		return nil, false, err
	}
	if _, personal := access.PersonalScopeFromContext(ctx); personal {
		return nil, false, fmt.Errorf("memory: personal scope cannot be published to global: %w", access.ErrDenied)
	}
	if !s.publication.Enabled || !s.publication.HasApprovers() {
		return nil, false, fmt.Errorf("memory: global publication is not enabled with independent approvers: %w", access.ErrDenied)
	}
	if strings.TrimSpace(in.ObservationID) == "" || strings.TrimSpace(in.Project) == "" || in.Project == "*" {
		return nil, false, fmt.Errorf("memory: global publication requires observation_id and an explicit project: %w", ErrInvalidEvolutionInput)
	}
	if !s.publication.ProjectHasApprovers(in.Project) {
		return nil, false, fmt.Errorf("memory: no independent global publication approver configured for project %q: %w", in.Project, access.ErrDenied)
	}
	if identity, bound := access.IdentityFromContext(ctx); bound && identity.ProjectID != "" && in.Project != identity.ProjectID {
		return nil, false, fmt.Errorf("memory: global publication project mismatch: %w", access.ErrDenied)
	}
	if fixed, fixedProject, ok := access.FixedScopeFromContext(ctx); ok && fixedProject != "" && (fixed != actor || in.Project != fixedProject) {
		return nil, false, fmt.Errorf("memory: global publication project mismatch: %w", access.ErrDenied)
	}
	// Publication applications inherit the same Capture + Write capability and
	// subject/project permission envelope as ordinary writes. Managed read-only
	// or write-disabled sessions cannot gain a new path through a write tool.
	if boundActor, boundProject, scopeErr := access.Scope(ctx, actor, in.Project, access.Capture); scopeErr != nil {
		return nil, false, fmt.Errorf("memory: global publication capture scope denied: %w", scopeErr)
	} else if boundActor != actor || boundProject != in.Project {
		return nil, false, fmt.Errorf("memory: global publication scope mismatch: %w", access.ErrDenied)
	}
	if _, _, scopeErr := access.Scope(ctx, actor, in.Project, access.Write); scopeErr != nil {
		return nil, false, fmt.Errorf("memory: global publication write scope denied: %w", scopeErr)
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
	in.Reason = strings.TrimSpace(in.Reason)
	if len(in.Reason) > 4096 {
		return nil, false, fmt.Errorf("memory: global publication application reason exceeds 4096 bytes: %w", ErrInvalidEvolutionInput)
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
	grant := GlobalGrant{
		ObservationID: o.ID, SourceProject: o.Project, AuthorID: o.AgentID,
		ContentHash: o.ContentHash, AudienceSubject: in.AudienceSubject,
		ApplicableProject: in.ApplicableProject, ApplicationBasis: in.Reason, Status: "pending",
		RequestedBy: actor, ValidUntil: in.ValidUntil.UTC(), EventKey: key,
		CreatedAt: now, UpdatedAt: now,
	}
	grant.PayloadHash = GlobalPublicationPayloadHash(grant.ObservationID, grant.SourceProject, grant.AuthorID, grant.ContentHash, grant.AudienceSubject, grant.ApplicableProject, grant.RequestedBy, grant.ValidUntil, grant.ApplicationBasis)
	grant.ID = newGlobalGrantID()
	g, replayed, err := store.ApplyGlobalPublication(ctx, grant)
	grantResult, replayedResult, applyErr = g, replayed, err
	return grantResult, replayedResult, applyErr
}

// ApproveGlobalPublication independently approves a pending grant. Approval
// authority comes only from the independent publication approver config, with
// a trusted subject and matching project binding; verification authority never
// grants publication authority.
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
	boundProject, err := actorBoundProject(ctx)
	if err != nil {
		return nil, false, err
	}
	in.Project = strings.TrimSpace(in.Project)
	if in.Project != "" && in.Project != boundProject {
		return nil, false, fmt.Errorf("memory: approver project argument mismatch: %w", access.ErrDenied)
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
	if boundProject != g.SourceProject {
		return nil, false, fmt.Errorf("memory: approver project binding does not match source project: %w", access.ErrDenied)
	}
	if !s.publication.ApproverAllowed(g.SourceProject, approver) {
		return nil, false, fmt.Errorf("memory: approver is not configured for global publication in project %q: %w", g.SourceProject, access.ErrDenied)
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
	payloadHash := GlobalApprovalPayloadHash("global.publication.approve", id, approver, basis, key)
	return store.ApproveGlobalPublication(ctx, id, approver, basis, key, payloadHash, now)
}

// RevokeGlobalPublication revokes a grant. The author/requester/approver or an
// independently configured publication approver for the source project (with a
// matching trusted project binding) may revoke. Revocation records the revoker
// and basis and is terminal, so replay cannot restore access.
func (s *Service) RevokeGlobalPublication(ctx context.Context, in GlobalApprovalInput) (*GlobalGrant, bool, error) {
	actor, err := trustedActor(ctx)
	if err != nil {
		return nil, false, err
	}
	if _, personal := access.PersonalScopeFromContext(ctx); personal {
		return nil, false, fmt.Errorf("memory: personal scope cannot revoke global publication: %w", access.ErrDenied)
	}
	key, err := validateEventKey(in.EventKey)
	if err != nil {
		return nil, false, err
	}
	boundProject, err := actorBoundProject(ctx)
	if err != nil {
		return nil, false, err
	}
	in.Project = strings.TrimSpace(in.Project)
	if in.Project != "" && in.Project != boundProject {
		return nil, false, fmt.Errorf("memory: revoker project argument mismatch: %w", access.ErrDenied)
	}
	store, ok := s.store.(GlobalPublicationStore)
	if !ok {
		return nil, false, fmt.Errorf("memory: store does not support global publications")
	}
	g, err := store.GetGlobalGrant(ctx, strings.TrimSpace(in.GrantID))
	if err != nil {
		return nil, false, err
	}
	if boundProject != g.SourceProject {
		return nil, false, fmt.Errorf("memory: revoker project binding does not match source project: %w", access.ErrDenied)
	}
	allowed := actor == g.AuthorID || actor == g.RequestedBy || actor == g.ApprovedBy || s.publication.ApproverAllowed(g.SourceProject, actor)
	if !allowed {
		return nil, false, fmt.Errorf("memory: global publication revocation denied: %w", access.ErrDenied)
	}
	basis := strings.TrimSpace(in.Basis)
	if basis == "" {
		return nil, false, fmt.Errorf("memory: global revocation requires a basis: %w", ErrInvalidEvolutionInput)
	}
	payloadHash := GlobalApprovalPayloadHash("global.publication.revoke", g.ID, actor, basis, key)
	return store.RevokeGlobalPublication(ctx, g.ID, actor, basis, key, payloadHash, s.clock().UTC())
}

func newGlobalGrantID() string {
	return ulid.Make().String()
}

// ListGlobalPublications lists grants visible to the caller within the
// caller's trusted project binding. Verification reviewers gain no listing
// authority; only independent publication approvers do.
func (s *Service) ListGlobalPublications(ctx context.Context) ([]GlobalGrant, error) {
	actor, err := trustedActor(ctx)
	if err != nil {
		return nil, err
	}
	if _, personal := access.PersonalScopeFromContext(ctx); personal {
		return nil, fmt.Errorf("memory: personal scope cannot list global publications: %w", access.ErrDenied)
	}
	boundProject, err := actorBoundProject(ctx)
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
		if g.SourceProject != boundProject {
			continue
		}
		if actor == g.AuthorID || actor == g.RequestedBy || actor == g.ApprovedBy || actor == g.AudienceSubject || s.publication.ApproverAllowed(g.SourceProject, actor) {
			out = append(out, g)
		}
	}
	return out, nil
}
