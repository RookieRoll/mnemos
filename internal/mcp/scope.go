package mcp

import (
	"context"
	"fmt"
	"strings"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/memory"
)

// toolScope parses the optional scope parameter. Empty preserves the legacy
// project wire contract; invalid values fail closed.
func toolScope(raw string) (memory.Scope, error) {
	return memory.ParseScope(raw)
}

// scopeSubject resolves a trusted subject for personal/global scope from the
// configured host binding or a validated transport identity — never from a
// request body field. A conflicting request agent_id is rejected.
func (s *Server) scopeSubject(ctx context.Context, agentID string) (string, error) {
	var subject string
	if s.fixedAgentEnabled() {
		subject = s.cfg.FixedAgentID
		if agentID != "" && agentID != subject {
			return "", fmt.Errorf("%w: agent_id does not match trusted subject", access.ErrDenied)
		}
		return subject, nil
	}
	if sub, ok := access.PersonalScopeFromContext(ctx); ok {
		subject = sub
	} else if identity, ok := access.IdentityFromContext(ctx); ok && strings.TrimSpace(identity.SubjectID) != "" {
		subject = identity.SubjectID
	} else if sub, ok := access.TrustedSubjectFromContext(ctx); ok {
		subject = sub
	} else if sub, _, ok := access.FixedScopeFromContext(ctx); ok && strings.TrimSpace(sub) != "" {
		subject = sub
	}
	if strings.TrimSpace(subject) == "" {
		return "", fmt.Errorf("%w: trusted subject required", access.ErrDenied)
	}
	if agentID != "" && agentID != subject {
		return "", fmt.Errorf("%w: agent_id does not match trusted subject", access.ErrDenied)
	}
	return subject, nil
}

// prepareWriteScope validates an explicit write scope before the handler builds
// a SaveInput. It rejects wildcard projects, personal/project conflicts, and
// server-invisible global writes.
func (s *Server) prepareWriteScope(ctx context.Context, scope memory.Scope, agentID, project, sessionID string) (context.Context, string, error) {
	switch scope {
	case memory.ScopePersonal:
		if strings.TrimSpace(project) != "" || project == "*" {
			return ctx, "", fmt.Errorf("%w: personal scope cannot carry project", access.ErrDenied)
		}
		subject, err := s.scopeSubject(ctx, agentID)
		if err != nil {
			return ctx, "", err
		}
		ctx = access.WithPersonalScope(ctx, subject)
		if strings.TrimSpace(sessionID) != "" && s.cfg.Memory != nil {
			sess, err := s.cfg.Memory.GetPersonalSession(ctx, subject, sessionID)
			if err != nil || sess.OwnerID != subject {
				return ctx, "", fmt.Errorf("%w: personal session is not owned by subject", access.ErrDenied)
			}
		}
		return ctx, "", nil
	case memory.ScopeProject:
		if strings.TrimSpace(project) == "" || project == "*" || project == GlobalProject {
			return ctx, "", fmt.Errorf("%w: project scope requires an explicit project", access.ErrDenied)
		}
		resolved, err := s.fixedResolvedProject(project, true)
		if err != nil {
			return ctx, "", err
		}
		if strings.TrimSpace(resolved) == "" || resolved == "*" || resolved == GlobalProject {
			return ctx, "", fmt.Errorf("%w: project scope requires an explicit project", access.ErrDenied)
		}
		if err := s.validateFixedWriteSession(ctx, sessionID, resolved); err != nil {
			return ctx, "", err
		}
		if s.fixedAgentEnabled() {
			ctx = s.withFixedScope(ctx, resolved)
			if s.cfg.FixedHTTP {
				ctx = access.WithSharedProjectRead(ctx)
			}
		}
		return ctx, resolved, nil
	default:
		return ctx, "", fmt.Errorf("%w: scope %q is not writable", access.ErrDenied, scope)
	}
}

// prepareReadScope validates an explicit read scope. Empty keeps the legacy
// handler path untouched (so old clients retain their original restrictions).
func (s *Server) prepareReadScope(ctx context.Context, scope memory.Scope, agentID, project string) (context.Context, memory.Scope, string, string, error) {
	if scope == "" {
		return ctx, "", agentID, project, nil
	}
	switch scope {
	case memory.ScopePersonal:
		if strings.TrimSpace(project) != "" || project == "*" {
			return ctx, "", "", "", fmt.Errorf("%w: personal scope cannot carry project", access.ErrDenied)
		}
		subject, err := s.scopeSubject(ctx, agentID)
		if err != nil {
			return ctx, "", "", "", err
		}
		ctx = access.WithPersonalScope(ctx, subject)
		ctx = memory.WithReadScope(ctx, memory.ScopePersonal, subject, "")
		return ctx, scope, subject, "", nil
	case memory.ScopeProject:
		if strings.TrimSpace(project) == "" || project == "*" || project == GlobalProject {
			return ctx, "", "", "", fmt.Errorf("%w: project scope requires an explicit project", access.ErrDenied)
		}
		resolved, err := s.fixedResolvedProject(project, false)
		if err != nil {
			return ctx, "", "", "", err
		}
		if strings.TrimSpace(resolved) == "" || resolved == "*" || resolved == GlobalProject {
			return ctx, "", "", "", fmt.Errorf("%w: project scope requires an explicit project", access.ErrDenied)
		}
		if s.fixedAgentEnabled() {
			ctx = s.withFixedScope(ctx, resolved)
			if s.cfg.FixedHTTP {
				ctx = access.WithSharedProjectRead(ctx)
			}
		}
		ctx = memory.WithReadScope(ctx, memory.ScopeProject, agentID, resolved)
		return ctx, scope, agentID, resolved, nil
	case memory.ScopeGlobal, memory.ScopeCombined:
		if strings.TrimSpace(project) == "*" {
			return ctx, "", "", "", fmt.Errorf("%w: wildcard project is not allowed", access.ErrDenied)
		}
		subject, err := s.scopeSubject(ctx, agentID)
		if err != nil {
			return ctx, "", "", "", err
		}
		if s.fixedAgentEnabled() && strings.TrimSpace(project) != "" {
			ctx = s.withFixedScope(ctx, project)
			if s.cfg.FixedHTTP {
				ctx = access.WithSharedProjectRead(ctx)
			}
		}
		ctx = access.WithTrustedSubject(ctx, subject)
		ctx = memory.WithReadScope(ctx, scope, subject, project)
		return ctx, scope, subject, project, nil
	default:
		return ctx, "", "", "", fmt.Errorf("%w: unsupported read scope %q", access.ErrDenied, scope)
	}
}

// resolveReadScopeForTool is used by handlers whose legacy branch resolves a
// default project. Explicit scopes never inherit the default project.
func (s *Server) resolveReadScopeForTool(ctx context.Context, rawScope, agentID, project string) (context.Context, memory.Scope, string, string, bool, error) {
	scope, err := toolScope(rawScope)
	if err != nil {
		return ctx, "", "", "", false, err
	}
	if scope == "" {
		return ctx, "", agentID, project, false, nil
	}
	ctx, scope, agentID, project, err = s.prepareReadScope(ctx, scope, agentID, project)
	return ctx, scope, agentID, project, true, err
}
