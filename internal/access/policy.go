// Package access defines the trusted, session-bound authorization envelope
// used by transports before they call memory services.
package access

import (
	"context"
	"errors"
	"strings"
)

type contextKey struct{}

// fixedScopeKey carries a standalone stdio fixed subject and project scope.
type fixedScopeKey struct{}

// personalScopeKey marks a trusted subject confirmed for the personal
// no-project domain. It is only set by trusted transports after validating the
// request; it never grants project access.
type personalScopeKey struct{}

// sharedProjectReadKey marks a fixed-scope read that may include same-project
// curated knowledge shared read-only by other Bots.
type sharedProjectReadKey struct{}

// fixedScope is the default ownership scope for standalone stdio requests.
type fixedScope struct {
	SubjectID string
	ProjectID string
}

// WithFixedScope binds a standalone fixed subject/project scope to ctx.
func WithFixedScope(ctx context.Context, subjectID, projectID string) context.Context {
	return context.WithValue(ctx, fixedScopeKey{}, fixedScope{SubjectID: subjectID, ProjectID: projectID})
}

// FixedScopeFromContext returns the standalone fixed scope attached to ctx.
func FixedScopeFromContext(ctx context.Context) (subjectID, projectID string, ok bool) {
	fixed, ok := ctx.Value(fixedScopeKey{}).(fixedScope)
	return fixed.SubjectID, fixed.ProjectID, ok
}

// HasFixedScope reports whether ctx carries a standalone fixed scope.
func HasFixedScope(ctx context.Context) bool {
	_, _, ok := FixedScopeFromContext(ctx)
	return ok
}

// WithPersonalScope binds a trusted subject to the owner-only personal domain.
// It is a domain authorization marker, never proof that the current task has no
// project; callers must also validate an explicit TrustedTask no-project state.
func WithPersonalScope(ctx context.Context, subjectID string) context.Context {
	return context.WithValue(ctx, personalScopeKey{}, personalScope{SubjectID: subjectID})
}

type personalScope struct{ SubjectID string }

type trustedSubjectKey struct{}

// WithTrustedSubject binds a subject already validated by a trusted transport.
// It identifies the subject only; it does not assert that the current task has
// no project. Personal/no-project reads require a separate TrustedTask state.
func WithTrustedSubject(ctx context.Context, subjectID string) context.Context {
	return context.WithValue(ctx, trustedSubjectKey{}, subjectID)
}

// TrustedSubjectFromContext returns a validated transport subject marker.
func TrustedSubjectFromContext(ctx context.Context) (string, bool) {
	v, _ := ctx.Value(trustedSubjectKey{}).(string)
	return v, v != ""
}

// PersonalScopeFromContext returns the trusted personal-domain subject.
func PersonalScopeFromContext(ctx context.Context) (string, bool) {
	p, ok := ctx.Value(personalScopeKey{}).(personalScope)
	return p.SubjectID, ok && p.SubjectID != ""
}

// TaskProjectState is the server-side host's explicit project state for the
// current task. The zero value is unknown and must fail closed; no-project is
// never inferred from a missing request field, FixedAgentID, or scope value.
type TaskProjectState uint8

const (
	TaskProjectUnknown TaskProjectState = iota
	TaskProjectExplicitNone
	TaskProjectExplicitBound
)

// TrustedTask is the per-task state a trusted transport attaches after it has
// authenticated both the subject and the current task's project state.
type TrustedTask struct {
	SubjectID string
	ProjectID string
	Project   TaskProjectState
}

type trustedTaskKey struct{}

// WithTrustedTask binds an explicit host task state to ctx. Only trusted
// transport adapters may call it; payload fields and model output must not.
func WithTrustedTask(ctx context.Context, task TrustedTask) context.Context {
	return context.WithValue(ctx, trustedTaskKey{}, task)
}

// TrustedTaskFromContext returns the raw host task state marker.
func TrustedTaskFromContext(ctx context.Context) (TrustedTask, bool) {
	task, ok := ctx.Value(trustedTaskKey{}).(TrustedTask)
	return task, ok
}

// TrustedNoProjectSubject returns the subject only when the trusted transport
// explicitly declared this task as no-project (TaskProjectExplicitNone) with a
// non-empty subject and no conflicting project, identity, fixed-scope, or
// personal-domain binding. Any unknown or malformed state fails closed.
func TrustedNoProjectSubject(ctx context.Context) (string, bool) {
	task, ok := ctx.Value(trustedTaskKey{}).(TrustedTask)
	if !ok {
		return "", false
	}
	subject := strings.TrimSpace(task.SubjectID)
	if task.Project != TaskProjectExplicitNone || subject == "" || strings.TrimSpace(task.ProjectID) != "" {
		return "", false
	}
	if _, ok := IdentityFromContext(ctx); ok {
		return "", false
	}
	if _, _, ok := FixedScopeFromContext(ctx); ok {
		return "", false
	}
	if sub, ok := TrustedSubjectFromContext(ctx); ok && sub != subject {
		return "", false
	}
	if sub, ok := PersonalScopeFromContext(ctx); ok && sub != subject {
		return "", false
	}
	return subject, true
}

// ValidateTrustedTask rejects a present but malformed/unknown task state. An
// absent task state stays valid for legacy project operations; personal and
// no-project modes separately require TrustedNoProjectSubject.
func ValidateTrustedTask(ctx context.Context) error {
	task, ok := ctx.Value(trustedTaskKey{}).(TrustedTask)
	if !ok {
		return nil
	}
	if strings.TrimSpace(task.SubjectID) == "" {
		return ErrDenied
	}
	switch task.Project {
	case TaskProjectExplicitNone:
		if strings.TrimSpace(task.ProjectID) != "" {
			return ErrDenied
		}
	case TaskProjectExplicitBound:
		if strings.TrimSpace(task.ProjectID) == "" {
			return ErrDenied
		}
	default:
		return ErrDenied
	}
	return nil
}

// WithTrustedNoProjectTask binds a trusted subject and an explicit no-project
// task state. It is used by trusted adapters and positive service tests; the
// production serve transports currently do not have such host state and stay
// closed instead of inferring it from FixedAgentID or omitted fields.
func WithTrustedNoProjectTask(ctx context.Context, subjectID string) context.Context {
	subjectID = strings.TrimSpace(subjectID)
	ctx = WithTrustedSubject(ctx, subjectID)
	return WithTrustedTask(ctx, TrustedTask{SubjectID: subjectID, Project: TaskProjectExplicitNone})
}

// WithTrustedPersonalTask additionally marks the already-validated owner-only
// personal domain for direct service/storage fixtures. Production transports
// validate the task state first and then set the personal domain marker.
func WithTrustedPersonalTask(ctx context.Context, subjectID string) context.Context {
	ctx = WithTrustedNoProjectTask(ctx, subjectID)
	return WithPersonalScope(ctx, strings.TrimSpace(subjectID))
}

// WithSharedProjectRead marks a fixed-scope read as eligible for same-project
// cross-Bot read-only sharing of curated formal knowledge.
func WithSharedProjectRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, sharedProjectReadKey{}, true)
}

// SharedProjectReadFromContext reports whether ctx carries the sharing marker
// inside a fixed scope.
func SharedProjectReadFromContext(ctx context.Context) bool {
	marked, _ := ctx.Value(sharedProjectReadKey{}).(bool)
	return marked && HasFixedScope(ctx)
}

// WithEffective binds a validated host policy to a request context. Only a
// trusted adapter that loaded the policy may call this function.
func WithEffective(ctx context.Context, effective Effective) context.Context {
	return context.WithValue(ctx, contextKey{}, effective)
}

// Bound reports whether a trusted host policy is attached to the context.
func Bound(ctx context.Context) bool {
	_, ok := ctx.Value(contextKey{}).(Effective)
	return ok
}

// IdentityFromContext returns the trusted identity carried by an authorized request.
func IdentityFromContext(ctx context.Context) (Identity, bool) {
	effective, ok := ctx.Value(contextKey{}).(Effective)
	return effective.Identity, ok
}

// Capability selects one independently controlled memory action.
type Capability uint8

const (
	Recall Capability = iota + 1
	Inject
	Capture
	Write
	Touch
)

// Enforce verifies the optional session grant against requested scope. Contexts
// without a grant preserve legacy behavior for old clients and default sessions.
func Enforce(ctx context.Context, subjectID, projectID string, capability Capability) error {
	_, _, err := Scope(ctx, subjectID, projectID, capability)
	return err
}

// Scope applies a validated grant and returns its authoritative subject and
// project. With no grant it returns the supplied legacy labels unchanged.
func Scope(ctx context.Context, subjectID, projectID string, capability Capability) (string, string, error) {
	if err := ValidateTrustedTask(ctx); err != nil {
		return "", "", err
	}
	if p, ok := PersonalScopeFromContext(ctx); ok {
		taskSubject, taskOK := TrustedNoProjectSubject(ctx)
		if !taskOK || taskSubject != p {
			return "", "", ErrDenied
		}
		if subjectID != "" && subjectID != p {
			return "", "", ErrDenied
		}
		if projectID != "" {
			return "", "", ErrDenied
		}
		return p, "", nil
	}
	effective, ok := ctx.Value(contextKey{}).(Effective)
	if !ok {
		if fixed, fixedOK := ctx.Value(fixedScopeKey{}).(fixedScope); fixedOK {
			if fixed.SubjectID == "" || fixed.ProjectID == "" {
				return "", "", ErrDenied
			}
			if (subjectID != "" && subjectID != fixed.SubjectID) || (projectID != "" && projectID != fixed.ProjectID) {
				return "", "", ErrDenied
			}
			if err := validateTaskBoundProject(ctx, fixed.SubjectID, fixed.ProjectID); err != nil {
				return "", "", err
			}
			return fixed.SubjectID, fixed.ProjectID, nil
		}
		if err := validateTaskBoundProject(ctx, subjectID, projectID); err != nil {
			return "", "", err
		}
		return subjectID, projectID, nil
	}
	if (subjectID != "" && subjectID != effective.Identity.SubjectID) ||
		(projectID != "" && projectID != effective.Identity.ProjectID) {
		return "", "", ErrDenied
	}
	allowed := false
	switch capability {
	case Recall:
		allowed = effective.Recall
	case Inject:
		allowed = effective.Inject
	case Capture:
		allowed = effective.Capture
	case Write:
		allowed = effective.Write
	case Touch:
		allowed = effective.Touch
	}
	if !allowed {
		return "", "", ErrDenied
	}
	if err := validateTaskBoundProject(ctx, effective.Identity.SubjectID, effective.Identity.ProjectID); err != nil {
		return "", "", err
	}
	return effective.Identity.SubjectID, effective.Identity.ProjectID, nil
}

func validateTaskBoundProject(ctx context.Context, subjectID, projectID string) error {
	task, ok := ctx.Value(trustedTaskKey{}).(TrustedTask)
	if !ok {
		return nil
	}
	if task.Project != TaskProjectExplicitBound || strings.TrimSpace(subjectID) == "" || strings.TrimSpace(projectID) == "" ||
		task.SubjectID != strings.TrimSpace(subjectID) || task.ProjectID != strings.TrimSpace(projectID) {
		return ErrDenied
	}
	return nil
}

// CapabilityAllowed reports whether the current trusted context grants the
// capability for domain-scoped reads that do not resolve a project label.
// Legacy ungranted contexts keep their historical allow behavior; fixed and
// personal scopes carry all capabilities once the trusted transport validated
// the subject, and managed effective policies check their explicit booleans.
func CapabilityAllowed(ctx context.Context, capability Capability) bool {
	if _, ok := PersonalScopeFromContext(ctx); ok {
		return true
	}
	if effective, ok := ctx.Value(contextKey{}).(Effective); ok {
		switch capability {
		case Recall:
			return effective.Recall
		case Inject:
			return effective.Inject
		case Capture:
			return effective.Capture
		case Write:
			return effective.Write
		case Touch:
			return effective.Touch
		}
		return false
	}
	return true
}

// EnforceStored verifies ownership of an already stored record. Fixed scope
// contexts require exact, non-empty subject and project attribution: request
// omission is completed by Scope, while a stored row with empty or foreign
// attribution is denied. Managed and legacy contexts keep Enforce semantics.
func EnforceStored(ctx context.Context, subjectID, projectID string, capability Capability) error {
	if p, ok := PersonalScopeFromContext(ctx); ok {
		if p == "" || subjectID != p || projectID != "" {
			return ErrDenied
		}
		return nil
	}
	if _, managed := ctx.Value(contextKey{}).(Effective); !managed {
		if fixed, ok := ctx.Value(fixedScopeKey{}).(fixedScope); ok {
			if fixed.SubjectID == "" || fixed.ProjectID == "" ||
				subjectID != fixed.SubjectID || projectID != fixed.ProjectID {
				return ErrDenied
			}
		}
	}
	return Enforce(ctx, subjectID, projectID, capability)
}

// Stable identity fields are supplied by a trusted host binding, never by a
// model-authored memory request.
type Identity struct {
	HostID       string
	SubjectID    string
	ProjectID    string
	WorkspaceID  string
	HostInstance string
	SessionID    string
}

// Mode controls the delegated subject's access to long-lived memory.
type Mode string

const (
	// Closed disables all delegated knowledge access.
	Closed Mode = "closed"
	// ReadOnly permits recall, injection, and capture only as configured.
	ReadOnly Mode = "read_only"
	// ReadWrite permits writes only for the host-selected writer subject.
	ReadWrite Mode = "read_write"
)

// Policy is the host-authorized grant for one exact bound session.
type Policy struct {
	Identity Identity
	Mode     Mode
	WriterID string
	Recall   bool
	Inject   bool
	Capture  bool
	Touch    bool
}

// RequestScope contains model/transport requested labels. They can narrow a
// trusted grant but cannot replace its identity.
type RequestScope struct {
	SubjectID string
	ProjectID string
}

// Effective is the only scope a transport should pass to data services.
type Effective struct {
	Identity Identity
	Recall   bool
	Inject   bool
	Capture  bool
	Touch    bool
	Write    bool
}

// ErrDenied marks a scope or capability request rejected by host policy.
var ErrDenied = errors.New("access: denied by host policy")

// Resolve intersects request labels with a host-authorized session policy.
// Omitted labels inherit the trusted identity; conflicting labels are denied.
func Resolve(policy Policy, request RequestScope) (Effective, error) {
	id := policy.Identity
	if !complete(id) || (policy.Mode != Closed && policy.Mode != ReadOnly && policy.Mode != ReadWrite) {
		return Effective{}, ErrDenied
	}
	if (request.SubjectID != "" && request.SubjectID != id.SubjectID) ||
		(request.ProjectID != "" && request.ProjectID != id.ProjectID) {
		return Effective{}, ErrDenied
	}
	e := Effective{Identity: id}
	if policy.Mode == Closed {
		return e, nil
	}
	e.Recall, e.Inject, e.Capture, e.Touch = policy.Recall, policy.Inject, policy.Capture, policy.Touch
	e.Write = policy.Mode == ReadWrite && policy.WriterID != "" && policy.WriterID == id.SubjectID
	return e, nil
}

func complete(id Identity) bool {
	return strings.TrimSpace(id.HostID) != "" && strings.TrimSpace(id.SubjectID) != "" &&
		strings.TrimSpace(id.ProjectID) != "" && strings.TrimSpace(id.WorkspaceID) != "" &&
		strings.TrimSpace(id.HostInstance) != "" && strings.TrimSpace(id.SessionID) != ""
}
