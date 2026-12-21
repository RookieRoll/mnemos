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

type globalReadContextKey struct{}

// WithGlobalReadEnabled records whether the current service instance currently
// permits projection of approved global grants. Storage queries consult this
// marker so disabling global publication or clearing its independent approvers
// removes existing grants from every read entrypoint without deleting history.
// Absent markers keep legacy direct-store behavior for callers outside a
// Service; production transports always attach the Service-bound value.
func WithGlobalReadEnabled(ctx context.Context, enabled bool) context.Context {
	return context.WithValue(ctx, globalReadContextKey{}, enabled)
}

// GlobalReadEnabled reports whether global grant projection is enabled on ctx.
func GlobalReadEnabled(ctx context.Context) bool {
	v, ok := ctx.Value(globalReadContextKey{}).(bool)
	if !ok {
		return true
	}
	return v
}

type authTimeContextKey struct{}

// WithAuthTime records the current authorization instant for a read. It is
// distinct from SearchInput.AsOf, which only selects the historical validity
// window of a record: grants, verification revocations and permissions are
// always evaluated at this current instant.
func WithAuthTime(ctx context.Context, at time.Time) context.Context {
	return context.WithValue(ctx, authTimeContextKey{}, at.UTC())
}

// AuthTimeFromContext returns the current authorization instant attached by a
// Service read; direct store callers fall back to time.Now().
func AuthTimeFromContext(ctx context.Context) (time.Time, bool) {
	t, ok := ctx.Value(authTimeContextKey{}).(time.Time)
	return t, ok && !t.IsZero()
}

// resolveScopeActor validates the optional scope and resolves the trusted
// subject/project for writes. Empty scope keeps legacy project behavior.
// personal requires no project and a trusted subject; global is not a write
// scope (publication uses its own approval workflow).
func resolveScopeActor(ctx context.Context, scope Scope, agentID, project string, capability access.Capability) (context.Context, Scope, string, string, error) {
	if err := access.ValidateTrustedTask(ctx); err != nil {
		return ctx, "", "", "", fmt.Errorf("memory: invalid trusted task project state: %w", access.ErrDenied)
	}
	if !access.CapabilityAllowed(ctx, capability) {
		return ctx, "", "", "", access.ErrDenied
	}
	if (capability == access.Capture || capability == access.Write) && (scope == ScopeGlobal || scope == ScopeCombined) {
		return ctx, "", "", "", fmt.Errorf("memory: %s scope is read-only: %w", scope, access.ErrDenied)
	}
	switch scope {
	case ScopePersonal:
		if strings.TrimSpace(project) != "" || project == "*" {
			return ctx, "", "", "", fmt.Errorf("memory: personal scope cannot carry project: %w", access.ErrDenied)
		}
		// Personal direct scope requires a server-side trusted subject plus an
		// explicit per-task no-project state from a trusted transport. Missing
		// bindings, an identity/fixed project binding, FixedAgentID, and a
		// caller-supplied scope value are never accepted as that proof.
		taskSubject, ok := access.TrustedNoProjectSubject(ctx)
		if !ok {
			return ctx, "", "", "", fmt.Errorf("memory: personal scope requires explicit trusted no-project task state: %w", access.ErrDenied)
		}
		subject, ok := access.TrustedSubjectFromContext(ctx)
		if !ok || strings.TrimSpace(subject) == "" {
			return ctx, "", "", "", fmt.Errorf("memory: personal scope requires a trusted subject: %w", access.ErrDenied)
		}
		if subject != taskSubject {
			return ctx, "", "", "", fmt.Errorf("memory: personal scope subject conflicts with task state: %w", access.ErrDenied)
		}
		if existing, ok := access.PersonalScopeFromContext(ctx); ok && existing != subject {
			return ctx, "", "", "", fmt.Errorf("memory: personal scope domain subject conflict: %w", access.ErrDenied)
		}
		if strings.TrimSpace(agentID) != "" && agentID != subject {
			return ctx, "", "", "", fmt.Errorf("memory: personal scope subject mismatch: %w", access.ErrDenied)
		}
		ctx = access.WithPersonalScope(ctx, subject)
		ctx = WithReadScope(ctx, ScopePersonal, subject, "")
		return ctx, ScopePersonal, subject, "", nil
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
		if identity, bound := access.IdentityFromContext(ctx); bound {
			if strings.TrimSpace(identity.ProjectID) == "" {
				return ctx, "", "", "", fmt.Errorf("memory: %s scope denied for a trusted identity without a complete project binding: %w", scope, access.ErrDenied)
			}
			if strings.TrimSpace(project) == "" || identity.ProjectID != project {
				return ctx, "", "", "", fmt.Errorf("memory: %s scope requires the bound project: %w", scope, access.ErrDenied)
			}
		}
		if _, fixedProject, fixedOK := access.FixedScopeFromContext(ctx); fixedOK {
			if strings.TrimSpace(fixedProject) == "" {
				return ctx, "", "", "", fmt.Errorf("memory: %s scope denied for a fixed scope without a complete project binding: %w", scope, access.ErrDenied)
			}
			if strings.TrimSpace(project) == "" || fixedProject != project {
				return ctx, "", "", "", fmt.Errorf("memory: %s scope requires the bound project: %w", scope, access.ErrDenied)
			}
		}
		if strings.TrimSpace(project) == "" {
			taskSubject, ok := access.TrustedNoProjectSubject(ctx)
			if !ok {
				return ctx, "", "", "", fmt.Errorf("memory: %s scope requires explicit trusted no-project task state: %w", scope, access.ErrDenied)
			}
			if taskSubject != subject {
				return ctx, "", "", "", fmt.Errorf("memory: %s scope subject conflicts with task state: %w", scope, access.ErrDenied)
			}
		} else if task, hasTask := access.TrustedTaskFromContext(ctx); hasTask {
			switch task.Project {
			case access.TaskProjectExplicitBound:
				if strings.TrimSpace(task.SubjectID) == "" || task.SubjectID != subject || task.ProjectID != project {
					return ctx, "", "", "", fmt.Errorf("memory: %s scope conflicts with trusted project task state: %w", scope, access.ErrDenied)
				}
			case access.TaskProjectExplicitNone:
				return ctx, "", "", "", fmt.Errorf("memory: %s scope conflicts with no-project task state: %w", scope, access.ErrDenied)
			default:
				return ctx, "", "", "", fmt.Errorf("memory: %s scope denied for unknown task project state: %w", scope, access.ErrDenied)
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
	if subject, ok := access.TrustedSubjectFromContext(ctx); ok && strings.TrimSpace(subject) != "" {
		return subject, true
	}
	if identity, ok := access.IdentityFromContext(ctx); ok && strings.TrimSpace(identity.SubjectID) != "" {
		return identity.SubjectID, true
	}
	if subject, project, ok := access.FixedScopeFromContext(ctx); ok && strings.TrimSpace(subject) != "" {
		_ = project
		return subject, true
	}
	return "", false
}

// ReadVisibilityRechecker re-verifies candidate rows against current persisted
// scope/grant/verification state immediately before returning them.
type ReadVisibilityRechecker interface {
	RecheckReadVisible(ctx context.Context, id string, scope Scope, agentID, project string, includeRaw, includeStale bool, at time.Time) (bool, error)
}

// ReadVisibilityRecheckerAt separates the historical validity instant (asOf,
// zero for a live query) from the current authorization instant (now). Storage
// implements this so a historical read cannot resurrect a revoked/expired
// grant or a revoked verification, while an own record expired after asOf stays
// readable at asOf.
type ReadVisibilityRecheckerAt interface {
	RecheckReadVisibleAt(ctx context.Context, id string, scope Scope, agentID, project string, includeRaw, includeStale bool, asOf, now time.Time) (bool, error)
}

// recheckVisible returns the set of visible IDs for an explicit scope. Legacy
// empty scope returns nil and leaves the historical path untouched. IncludeRaw,
// the original historical instant (asOf, may be zero) and the current
// authorization instant are forwarded unchanged so initial screening and the
// pre-return recheck apply identical filters.
func (s *Service) recheckVisible(ctx context.Context, ids []string, scope Scope, agentID, project string, includeRaw, includeStale bool, asOf, now time.Time) (map[string]bool, error) {
	if scope == "" {
		return nil, nil
	}
	checker, ok := s.store.(ReadVisibilityRechecker)
	if !ok {
		return nil, fmt.Errorf("memory: visibility recheck unavailable")
	}
	atChecker, hasAt := s.store.(ReadVisibilityRecheckerAt)
	visible := make(map[string]bool, len(ids))
	for _, id := range ids {
		if visible[id] {
			continue
		}
		var ok bool
		var err error
		if hasAt {
			ok, err = atChecker.RecheckReadVisibleAt(ctx, id, scope, agentID, project, includeRaw, includeStale, asOf, now)
		} else {
			at := asOf
			if at.IsZero() {
				at = now
			}
			ok, err = checker.RecheckReadVisible(ctx, id, scope, agentID, project, includeRaw, includeStale, at)
		}
		if err != nil {
			return nil, err
		}
		visible[id] = ok
	}
	return visible, nil
}

// ScopedObservationGetter reads one explicit-scope row without touching
// access metadata. Legacy UntrackedGetter entrypoints remain project-only.
type ScopedObservationGetter interface {
	GetScopedUntracked(ctx context.Context, id string, scope Scope, agentID, project string) (*Observation, error)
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
	ctx = s.ReadContext(ctx)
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
	var o *Observation
	if scoped, ok := s.store.(ScopedObservationGetter); ok {
		o, err = scoped.GetScopedUntracked(ctx, id, scope, subject, project)
	} else {
		o, err = reader.GetUntracked(ctx, id)
	}
	if err != nil {
		return nil, err
	}
	visible, err := s.recheckVisible(ctx, []string{id}, scope, subject, project, false, false, time.Time{}, s.clock().UTC())
	if err != nil {
		return nil, err
	}
	if !visible[id] {
		return nil, ErrNotFound
	}
	return o, nil
}
