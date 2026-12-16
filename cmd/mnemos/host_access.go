package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/config"
	"github.com/polyxmedia/mnemos/internal/continuity"
	"github.com/polyxmedia/mnemos/internal/continuityflow"
	"github.com/polyxmedia/mnemos/internal/session"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func persistHostPolicy(ctx context.Context, repo access.Repository, policy access.Policy) (context.Context, error) {
	if repo == nil {
		return nil, fmt.Errorf("host policy repository is unavailable")
	}
	effective, err := access.Resolve(policy, access.RequestScope{})
	if err != nil {
		return nil, fmt.Errorf("resolve host policy: %w", err)
	}
	if err := repo.SavePolicy(ctx, policy); err != nil {
		return nil, fmt.Errorf("persist host session policy: %w", err)
	}
	return access.WithEffective(ctx, effective), nil
}

func bindProvidedHostPolicy(ctx context.Context, repo access.Repository, provider func(context.Context, string) (access.Policy, bool, error), binding continuityflow.SessionBinding) (context.Context, error) {
	if provider == nil {
		return nil, fmt.Errorf("trusted host policy provider is unavailable")
	}
	policy, enabled, err := provider(ctx, binding.SessionID)
	if err != nil {
		return nil, err
	}
	if !enabled || policy.Identity.SessionID != binding.SessionID || policy.Identity.SubjectID != binding.SubjectID || policy.Identity.ProjectID != binding.ProjectID || policy.Identity.WorkspaceID != binding.WorkspaceID {
		return nil, access.ErrDenied
	}
	return persistHostPolicy(ctx, repo, policy)
}

// trustedHostBinding is injected by a trusted host adapter outside request
// payloads. SessionID is a prebound existing session; Policy resolves a policy
// for a session the host adapter is opening. Neither is derived from payload
// fields or environment variables.
type trustedHostBinding struct {
	SessionID string
	Policy    func(context.Context, string) (access.Policy, bool, error)
}

type trustedHostKey struct{}

func withTrustedHostBinding(ctx context.Context, binding trustedHostBinding) context.Context {
	return context.WithValue(ctx, trustedHostKey{}, binding)
}

func trustedHostBindingFromContext(ctx context.Context) (trustedHostBinding, bool) {
	binding, ok := ctx.Value(trustedHostKey{}).(trustedHostBinding)
	return binding, ok
}

func managedHostBinding(ctx context.Context, cfg config.Config) (trustedHostBinding, bool, error) {
	if binding, ok := trustedHostBindingFromContext(ctx); ok {
		return binding, true, nil
	}
	if cfg.Access.Managed {
		return trustedHostBinding{}, true, fmt.Errorf("trusted host binding required: %w", access.ErrDenied)
	}
	return trustedHostBinding{}, false, nil
}

type boundCLIScope struct {
	Session   *session.Session
	Effective access.Effective
}

func canonicalWorkspaceKey(ctx context.Context, cwd string) (string, error) {
	workspace, err := (continuity.LocalResolver{}).Resolve(ctx, cwd, "")
	if err != nil {
		workspace, err = (continuity.LocalResolver{}).Resolve(ctx, cwd, cwd)
	}
	if err != nil {
		return "", err
	}
	return workspace.Key, nil
}

func openHostScopeDeps(ctx context.Context, cfg config.Config) (*storage.DB, *session.Service, error) {
	db, err := storage.Open(ctx, cfg.Storage.Path)
	if err != nil {
		return nil, nil, fmt.Errorf("open storage: %w", err)
	}
	return db, session.NewService(session.Config{Store: db.Sessions()}), nil
}

func loadBoundCLIScope(ctx context.Context, db *storage.DB, sessions *session.Service, binding trustedHostBinding, requestedSessionID, project, cwd string) (context.Context, boundCLIScope, error) {
	if binding.SessionID == "" {
		return ctx, boundCLIScope{}, fmt.Errorf("trusted host session unavailable: %w", access.ErrDenied)
	}
	if requestedSessionID != "" && requestedSessionID != binding.SessionID {
		return ctx, boundCLIScope{}, fmt.Errorf("trusted host session mismatch: %w", access.ErrDenied)
	}
	effective, found, err := access.LoadEffective(ctx, db.Access(), binding.SessionID, "", "")
	if err != nil {
		return ctx, boundCLIScope{}, fmt.Errorf("load trusted host policy: %w", err)
	}
	if !found {
		return ctx, boundCLIScope{}, access.ErrDenied
	}
	sess, err := sessions.Get(ctx, binding.SessionID)
	if err != nil {
		if errors.Is(err, session.ErrNotFound) {
			return ctx, boundCLIScope{}, access.ErrDenied
		}
		return ctx, boundCLIScope{}, fmt.Errorf("load trusted host session: %w", err)
	}
	if sess.EndedAt != nil || sess.AgentID != effective.Identity.SubjectID || sess.Project != effective.Identity.ProjectID {
		return ctx, boundCLIScope{}, access.ErrDenied
	}
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	key, err := canonicalWorkspaceKey(ctx, cwd)
	if err != nil || key != effective.Identity.WorkspaceID {
		return ctx, boundCLIScope{}, access.ErrDenied
	}
	if project != "" && project != effective.Identity.ProjectID {
		return ctx, boundCLIScope{}, access.ErrDenied
	}
	return access.WithEffective(ctx, effective), boundCLIScope{Session: sess, Effective: effective}, nil
}

func prepareManagedHook(ctx context.Context, in hookInput, neutral bool) (context.Context, *boundCLIScope, bool, error) {
	if access.Bound(ctx) {
		return ctx, nil, true, nil
	}
	cfg, err := readOperationConfig(ctx)
	if err != nil {
		return ctx, nil, false, nil
	}
	binding, managed, err := managedHostBinding(ctx, cfg)
	if !managed {
		return ctx, nil, false, nil
	}
	if err != nil {
		return ctx, nil, true, err
	}
	db, sessions, err := openHostScopeDeps(ctx, cfg)
	if err != nil {
		return ctx, nil, true, fmt.Errorf("managed hook storage unavailable: %w", err)
	}
	defer db.Close()
	requestedSession := ""
	if neutral {
		requestedSession = in.SessionID
	}
	boundCtx, scope, err := loadBoundCLIScope(ctx, db, sessions, binding, requestedSession, "", in.CWD)
	if err != nil {
		return ctx, nil, true, err
	}
	return boundCtx, &scope, true, nil
}

func newHostPolicyBinder(repo access.Repository, provider func(context.Context, string) (access.Policy, bool, error)) func(context.Context, continuityflow.SessionBinding) (context.Context, error) {
	return func(ctx context.Context, binding continuityflow.SessionBinding) (context.Context, error) {
		return bindProvidedHostPolicy(ctx, repo, provider, binding)
	}
}
