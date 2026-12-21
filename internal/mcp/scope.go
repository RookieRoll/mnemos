package mcp

import (
	"context"
	"fmt"
	"strings"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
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

// requireNoProjectTask allows personal only when a trusted transport supplied
// an explicit per-task no-project state matching the resolved server-side
// trusted subject. Missing bindings, FixedAgentID alone, omitted request
// fields, and caller-supplied scope values are never accepted as proof.
func requireNoProjectTask(ctx context.Context, subject string) error {
	if err := access.ValidateTrustedTask(ctx); err != nil {
		return fmt.Errorf("%w: invalid trusted task project state", access.ErrDenied)
	}
	subject = strings.TrimSpace(subject)
	if subject == "" {
		return fmt.Errorf("%w: personal scope requires a trusted subject", access.ErrDenied)
	}
	taskSubject, ok := access.TrustedNoProjectSubject(ctx)
	if !ok {
		return fmt.Errorf("%w: personal scope requires an explicit trusted no-project task state", access.ErrDenied)
	}
	if taskSubject != subject {
		return fmt.Errorf("%w: personal task state subject does not match trusted subject", access.ErrDenied)
	}
	return nil
}

// validateTaskForProject rejects malformed task state and, when a task state is
// present, requires it to be an explicit matching project binding.
func (s *Server) validateTaskForProject(ctx context.Context, agentID, project string) error {
	if err := access.ValidateTrustedTask(ctx); err != nil {
		return fmt.Errorf("%w: invalid trusted task project state", access.ErrDenied)
	}
	task, ok := access.TrustedTaskFromContext(ctx)
	if !ok {
		return nil
	}
	if strings.TrimSpace(project) == "" || task.Project != access.TaskProjectExplicitBound || task.ProjectID != project {
		return fmt.Errorf("%w: trusted task project state conflicts with requested project", access.ErrDenied)
	}
	subject, err := s.scopeSubject(ctx, agentID)
	if err != nil {
		return err
	}
	if task.SubjectID != subject {
		return fmt.Errorf("%w: trusted task subject conflicts with trusted subject", access.ErrDenied)
	}
	return nil
}

// requireBoundProjectMatches rejects an omitted or conflicting project for
// global/combined reads when the trusted source is already project-bound.
func requireBoundProjectMatches(ctx context.Context, project string) error {
	if identity, ok := access.IdentityFromContext(ctx); ok {
		if strings.TrimSpace(identity.ProjectID) == "" {
			return fmt.Errorf("%w: trusted identity is missing a project binding", access.ErrDenied)
		}
		if strings.TrimSpace(project) == "" || project != identity.ProjectID {
			return fmt.Errorf("%w: project-bound identity requires a matching project", access.ErrDenied)
		}
	}
	if _, fixedProject, ok := access.FixedScopeFromContext(ctx); ok {
		if strings.TrimSpace(fixedProject) == "" {
			return fmt.Errorf("%w: fixed scope is missing a project binding", access.ErrDenied)
		}
		if strings.TrimSpace(project) == "" || project != fixedProject {
			return fmt.Errorf("%w: project-bound fixed scope requires a matching project", access.ErrDenied)
		}
	}
	return nil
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
		if err := requireNoProjectTask(ctx, subject); err != nil {
			return ctx, "", err
		}
		ctx = access.WithTrustedSubject(ctx, subject)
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
		if err := s.validateTaskForProject(ctx, agentID, resolved); err != nil {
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
	if s.cfg.Memory != nil {
		ctx = s.cfg.Memory.ReadContext(ctx)
	}
	if scope == "" {
		return ctx, "", agentID, project, nil
	}
	if err := access.ValidateTrustedTask(ctx); err != nil {
		return ctx, "", "", "", fmt.Errorf("%w: invalid trusted task project state", access.ErrDenied)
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
		if err := requireNoProjectTask(ctx, subject); err != nil {
			return ctx, "", "", "", err
		}
		ctx = access.WithTrustedSubject(ctx, subject)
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
		if err := s.validateTaskForProject(ctx, agentID, resolved); err != nil {
			return ctx, "", "", "", err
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
		if err := requireBoundProjectMatches(ctx, project); err != nil {
			return ctx, "", "", "", err
		}
		subject, err := s.scopeSubject(ctx, agentID)
		if err != nil {
			return ctx, "", "", "", err
		}
		if strings.TrimSpace(project) == "" {
			if err := requireNoProjectTask(ctx, subject); err != nil {
				return ctx, "", "", "", err
			}
		} else if err := s.validateTaskForProject(ctx, agentID, project); err != nil {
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

// toolGlobalPublication applies to publish one existing eligible project
// observation through the three write tools' scope="global" branch. It never
// inserts a new observation and never approves its own request.
func (s *Server) rejectGlobalPublication(start time.Time, err error) (*mcpsdk.CallToolResult, any, error) {
	if s.cfg.Memory != nil {
		s.cfg.Memory.RecordPublicationRejected()
	}
	return s.rejectWrite(start, err)
}

func (s *Server) toolGlobalPublication(ctx context.Context, start time.Time, project, agentID, observationID, audience string, applicable *string, validUntil, eventKey, reason, sessionID string) (*mcpsdk.CallToolResult, any, error) {
	if s.cfg.Memory == nil {
		return s.rejectGlobalPublication(start, fmt.Errorf("memory service not wired"))
	}
	if strings.TrimSpace(sessionID) != "" {
		return s.rejectGlobalPublication(start, fmt.Errorf("%w: session_id is not applicable to a global publication application", memory.ErrInvalidEvolutionInput))
	}
	if strings.TrimSpace(project) == "" || project == "*" || project == GlobalProject {
		return s.rejectGlobalPublication(start, fmt.Errorf("%w: global publication requires an explicit source project", access.ErrDenied))
	}
	resolved, err := s.fixedResolvedProject(project, true)
	if err != nil {
		return s.rejectGlobalPublication(start, err)
	}
	if strings.TrimSpace(resolved) == "" || resolved == "*" || resolved == GlobalProject {
		return s.rejectGlobalPublication(start, fmt.Errorf("%w: global publication requires an explicit source project", access.ErrDenied))
	}
	subject, err := s.scopeSubject(ctx, agentID)
	if err != nil {
		return s.rejectGlobalPublication(start, err)
	}
	if err := s.validateTaskForProject(ctx, agentID, resolved); err != nil {
		return s.rejectGlobalPublication(start, err)
	}
	// Inherit the same capability/project checks as ordinary project writes even
	// before the service validates the source record. Managed transports without
	// Capture+Write or bound to another project fail here with no storage writes.
	if access.Bound(ctx) {
		if _, _, err := access.Scope(ctx, subject, resolved, access.Capture); err != nil {
			return s.rejectGlobalPublication(start, fmt.Errorf("global publication capture scope denied: %w", err))
		}
		if _, _, err := access.Scope(ctx, subject, resolved, access.Write); err != nil {
			return s.rejectGlobalPublication(start, fmt.Errorf("global publication write scope denied: %w", err))
		}
	}
	if strings.TrimSpace(observationID) == "" {
		return s.rejectGlobalPublication(start, fmt.Errorf("%w: global publication requires observation_id of an existing eligible record", memory.ErrInvalidEvolutionInput))
	}
	if strings.TrimSpace(audience) == "" {
		return s.rejectGlobalPublication(start, fmt.Errorf("%w: global publication requires an explicit audience_subject", memory.ErrInvalidEvolutionInput))
	}
	if applicable == nil {
		return s.rejectGlobalPublication(start, fmt.Errorf("%w: applicable_project is required (use empty string explicitly for a no-project audience)", memory.ErrInvalidEvolutionInput))
	}
	if strings.TrimSpace(validUntil) == "" {
		return s.rejectGlobalPublication(start, fmt.Errorf("%w: global publication requires valid_until", memory.ErrInvalidEvolutionInput))
	}
	expiry, err := parseTime(validUntil)
	if err != nil || expiry == nil {
		if err == nil {
			err = fmt.Errorf("valid_until is required")
		}
		return s.rejectGlobalPublication(start, fmt.Errorf("%w: %v", memory.ErrInvalidEvolutionInput, err))
	}
	ctx = access.WithTrustedSubject(ctx, subject)
	if s.fixedAgentEnabled() {
		ctx = access.WithFixedScope(ctx, subject, resolved)
	}
	g, replayed, err := s.cfg.Memory.ApplyGlobalPublication(ctx, memory.GlobalPublicationInput{
		ObservationID: observationID, Project: resolved, AudienceSubject: audience,
		ApplicableProject: *applicable, ValidUntil: *expiry, EventKey: eventKey, Reason: reason,
	})
	if err != nil {
		s.cfg.Memory.RecordWriteRejected(time.Since(start), err)
		return evolutionError(err)
	}
	resultName := "applied"
	if replayed {
		resultName = "replayed"
	}
	return s.finalizeWriteJSON(map[string]any{
		"grant_id": g.ID, "id": g.ID, "result": resultName, "replayed": replayed, "status": g.Status,
		"observation_id": g.ObservationID, "source_project": g.SourceProject, "author_id": g.AuthorID,
		"audience_subject": g.AudienceSubject, "applicable_project": g.ApplicableProject,
		"application_basis": g.ApplicationBasis,
		"valid_until":       g.ValidUntil, "event_key": g.EventKey,
	})
}
