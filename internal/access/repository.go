package access

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Repository persists session-bound host policy and durable event receipts.
// Implementations must keep receipt insertion in the caller's write transaction.
type Repository interface {
	Policy(ctx context.Context, sessionID string) (Policy, error)
	SavePolicy(ctx context.Context, policy Policy) error
}

// Revoker is optionally implemented by a repository that can withdraw a
// persisted grant immediately. Transports that do not support revocation
// still fail closed when a session ends because Policy joins active sessions.
type Revoker interface {
	RevokePolicy(ctx context.Context, sessionID string) error
}

// LoadEffective loads policy only for a transport-established current session.
// Callers must not pass a model-authored session ID here.
func LoadEffective(ctx context.Context, repo Repository, sessionID, subjectID, projectID string) (Effective, bool, error) {
	if repo == nil || sessionID == "" {
		return Effective{}, false, nil
	}
	policy, err := repo.Policy(ctx, sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return Effective{}, false, nil
	}
	if err != nil {
		return Effective{}, false, fmt.Errorf("access: load bound session policy: %w", err)
	}
	if policy.Identity.SessionID != sessionID {
		return Effective{}, false, ErrDenied
	}
	effective, err := Resolve(policy, RequestScope{SubjectID: subjectID, ProjectID: projectID})
	if err != nil {
		return Effective{}, false, err
	}
	return effective, true, nil
}
