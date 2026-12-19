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
	effective, ok := ctx.Value(contextKey{}).(Effective)
	if !ok {
		if fixed, fixedOK := ctx.Value(fixedScopeKey{}).(fixedScope); fixedOK {
			if fixed.SubjectID == "" || fixed.ProjectID == "" {
				return "", "", ErrDenied
			}
			if (subjectID != "" && subjectID != fixed.SubjectID) || (projectID != "" && projectID != fixed.ProjectID) {
				return "", "", ErrDenied
			}
			return fixed.SubjectID, fixed.ProjectID, nil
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
	return effective.Identity.SubjectID, effective.Identity.ProjectID, nil
}

// EnforceStored verifies ownership of an already stored record. Fixed scope
// contexts require exact, non-empty subject and project attribution: request
// omission is completed by Scope, while a stored row with empty or foreign
// attribution is denied. Managed and legacy contexts keep Enforce semantics.
func EnforceStored(ctx context.Context, subjectID, projectID string, capability Capability) error {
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
