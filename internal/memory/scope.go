package memory

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/polyxmedia/mnemos/internal/access"
)

// Scope names the storage/read domain introduced by scope revision B.
// Empty scope means legacy project behavior (the default for old clients).
type Scope string

const (
	ScopeProject  Scope = "project"
	ScopePersonal Scope = "personal"
	ScopeGlobal   Scope = "global"
	ScopeCombined Scope = "combined"
)

// ParseScope validates an explicit optional scope. Empty is legacy/project
// compatibility; aliases all/auto select combined reads. Values are lowercase.
func ParseScope(raw string) (Scope, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return "", nil
	case string(ScopeProject):
		return ScopeProject, nil
	case string(ScopePersonal):
		return ScopePersonal, nil
	case string(ScopeGlobal):
		return ScopeGlobal, nil
	case string(ScopeCombined), "all", "auto":
		return ScopeCombined, nil
	default:
		return "", fmt.Errorf("memory: invalid scope %q (project|personal|global|combined)", raw)
	}
}

// NormalizeScope maps legacy empty/project to project and validates the value.
func NormalizeScope(s Scope) (Scope, error) {
	switch s {
	case "", ScopeProject:
		return ScopeProject, nil
	case ScopePersonal, ScopeGlobal, ScopeCombined:
		return s, nil
	default:
		return "", fmt.Errorf("memory: invalid scope %q", s)
	}
}

func (s Scope) DBValue() string {
	if s == ScopePersonal {
		return string(ScopePersonal)
	}
	return string(ScopeProject)
}

// Read scope context marker lets read helpers that do not take a SearchInput
// (title index, pre-warm, cues, graph defaults) receive the explicit scope
// chosen by a trusted transport handler.
type readScopeContextKey struct{}

type readScopeContext struct {
	Scope   Scope
	Subject string
	Project string
}

// WithReadScope marks the current read context with an explicit scope and
// trusted subject. Handlers call it only after validating the request.
func WithReadScope(ctx context.Context, scope Scope, subject, project string) context.Context {
	return context.WithValue(ctx, readScopeContextKey{}, readScopeContext{Scope: scope, Subject: subject, Project: project})
}

// ReadScopeFromContext returns the explicit read scope marker, if any.
func ReadScopeFromContext(ctx context.Context) (Scope, string, string, bool) {
	v, ok := ctx.Value(readScopeContextKey{}).(readScopeContext)
	return v.Scope, v.Subject, v.Project, ok
}

// resolveScopeActor validates the optional scope and resolves the trusted
// subject/project for writes. Empty scope keeps legacy project behavior.
// personal requires no project and a trusted subject; global is not a write
// scope (publication uses its own approval workflow).
func resolveScopeActor(ctx context.Context, scope Scope, agentID, project string, capability access.Capability) (context.Context, Scope, string, string, error) {
	if !access.CapabilityAllowed(ctx, capability) {
		return ctx, "", "", "", access.ErrDenied
	}
	switch scope {
	case ScopePersonal:
		if strings.TrimSpace(project) != "" || project == "*" {
			return ctx, "", "", "", fmt.Errorf("memory: personal scope cannot carry project: %w", access.ErrDenied)
		}
		subject, ok := access.PersonalScopeFromContext(ctx)
		if !ok {
			if identity, bound := access.IdentityFromContext(ctx); bound && strings.TrimSpace(identity.SubjectID) != "" {
				subject, ok = identity.SubjectID, true
			}
		}
		if !ok {
			if fixed, _, fixedOK := access.FixedScopeFromContext(ctx); fixedOK && strings.TrimSpace(fixed) != "" {
				subject, ok = fixed, true
			}
		}
		if !ok || strings.TrimSpace(subject) == "" {
			return ctx, "", "", "", fmt.Errorf("memory: personal scope requires a trusted subject: %w", access.ErrDenied)
		}
		if strings.TrimSpace(agentID) != "" && agentID != subject {
			return ctx, "", "", "", fmt.Errorf("memory: personal scope subject mismatch: %w", access.ErrDenied)
		}
		return access.WithPersonalScope(ctx, subject), ScopePersonal, subject, "", nil
	case ScopeGlobal, ScopeCombined:
		if strings.TrimSpace(project) == "*" {
			return ctx, "", "", "", fmt.Errorf("memory: wildcard project is not allowed in project scope: %w", access.ErrDenied)
		}
		subject, ok := trustedSubject(ctx)
		if !ok {
			return ctx, "", "", "", fmt.Errorf("memory: %s scope requires a trusted subject: %w", scope, access.ErrDenied)
		}
		if strings.TrimSpace(agentID) != "" && agentID != subject {
			return ctx, "", "", "", fmt.Errorf("memory: %s scope subject mismatch: %w", scope, access.ErrDenied)
		}
		if project != "" {
			if identity, bound := access.IdentityFromContext(ctx); bound && identity.ProjectID != "" && identity.ProjectID != project {
				return ctx, "", "", "", fmt.Errorf("memory: %s scope project mismatch: %w", scope, access.ErrDenied)
			}
			if _, fixedProject, fixedOK := access.FixedScopeFromContext(ctx); fixedOK && fixedProject != "" && fixedProject != project {
				return ctx, "", "", "", fmt.Errorf("memory: %s scope project mismatch: %w", scope, access.ErrDenied)
			}
		}
		ctx = WithReadScope(ctx, scope, subject, project)
		return ctx, scope, subject, project, nil
	case ScopeProject:
		if strings.TrimSpace(project) == "" || project == "*" {
			return ctx, "", "", "", fmt.Errorf("memory: project scope requires an explicit project: %w", access.ErrDenied)
		}
		resolvedAgent, resolvedProject, err := access.Scope(ctx, agentID, project, capability)
		if err != nil {
			return ctx, "", "", "", fmt.Errorf("memory: project scope denied: %w", err)
		}
		ctx = WithReadScope(ctx, ScopeProject, resolvedAgent, resolvedProject)
		return ctx, ScopeProject, resolvedAgent, resolvedProject, nil
	default: // legacy empty
		return ctx, "", agentID, project, nil
	}
}

func trustedSubject(ctx context.Context) (string, bool) {
	if subject, ok := access.PersonalScopeFromContext(ctx); ok && strings.TrimSpace(subject) != "" {
		return subject, true
	}
	if subject, ok := access.TrustedSubjectFromContext(ctx); ok && strings.TrimSpace(subject) != "" {
		return subject, true
	}
	if identity, ok := access.IdentityFromContext(ctx); ok && strings.TrimSpace(identity.SubjectID) != "" {
		return identity.SubjectID, true
	}
	if subject, project, ok := access.FixedScopeFromContext(ctx); ok && strings.TrimSpace(subject) != "" && strings.TrimSpace(project) != "" {
		return subject, true
	}
	return "", false
}

// ReadVisibilityRechecker re-verifies candidate rows against current persisted
// scope/grant/verification state immediately before returning them.
type ReadVisibilityRechecker interface {
	RecheckReadVisible(ctx context.Context, id string, scope Scope, agentID, project string, includeStale bool, at time.Time) (bool, error)
}

// recheckVisible returns the set of visible IDs for an explicit scope. Legacy
// empty scope returns nil and leaves the historical path untouched.
func (s *Service) recheckVisible(ctx context.Context, ids []string, scope Scope, agentID, project string, includeStale bool, at time.Time) (map[string]bool, error) {
	if scope == "" {
		return nil, nil
	}
	checker, ok := s.store.(ReadVisibilityRechecker)
	if !ok {
		return nil, fmt.Errorf("memory: visibility recheck unavailable")
	}
	visible := make(map[string]bool, len(ids))
	for _, id := range ids {
		if visible[id] {
			continue
		}
		ok, err := checker.RecheckReadVisible(ctx, id, scope, agentID, project, includeStale, at)
		if err != nil {
			return nil, err
		}
		visible[id] = ok
	}
	return visible, nil
}

// ScopedGetInput selects one observation in an explicit scope.
type ScopedGetInput struct {
	Scope   Scope
	AgentID string
	Project string
}

// GetScoped returns one observation only when the explicit scope's current
// visibility predicate allows it. Legacy empty scope delegates to Get.
func (s *Service) GetScoped(ctx context.Context, id string, in ScopedGetInput) (*Observation, error) {
	scope, err := ParseScope(string(in.Scope))
	if err != nil {
		return nil, err
	}
	if scope == "" {
		return s.Get(ctx, id)
	}
	ctx = WithVerificationPolicy(ctx, s.verification)
	ctx, scope, subject, project, err := resolveScopeActor(ctx, scope, in.AgentID, in.Project, access.Recall)
	if err != nil {
		return nil, fmt.Errorf("memory: read scope denied: %w", err)
	}
	if scope == ScopePersonal {
		ctx = access.WithPersonalScope(ctx, subject)
	}
	reader, ok := s.store.(UntrackedGetter)
	if !ok {
		return nil, fmt.Errorf("memory: scoped ID lookup requires untracked store support")
	}
	o, err := reader.GetUntracked(ctx, id)
	if err != nil {
		return nil, err
	}
	visible, err := s.recheckVisible(ctx, []string{id}, scope, subject, project, false, s.clock().UTC())
	if err != nil {
		return nil, err
	}
	if !visible[id] {
		return nil, ErrNotFound
	}
	return o, nil
}
