package main

import (
	"context"
	"fmt"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/continuityflow"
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
