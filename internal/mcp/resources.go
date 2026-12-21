package mcp

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/session"
)

// registerResources attaches the four Mnemos MCP resources:
//
//	mnemos://session/current  — most recent open session
//	mnemos://skills/index     — slim skill index
//	mnemos://stats            — system statistics
//	mnemos://capabilities     — live mcp-memory-spec conformance
func (s *Server) registerResources() {
	s.sdk.AddResource(&mcpsdk.Resource{
		URI:         "mnemos://session/current",
		Name:        "Current session",
		Description: "Most recent open session with goal and project",
		MIMEType:    "application/json",
	}, s.readCurrentSession)

	s.sdk.AddResource(&mcpsdk.Resource{
		URI:         "mnemos://skills/index",
		Name:        "Skills index",
		Description: "All skills (name + description + effectiveness)",
		MIMEType:    "application/json",
	}, s.readSkillsIndex)

	s.sdk.AddResource(&mcpsdk.Resource{
		URI:         "mnemos://stats",
		Name:        "Stats",
		Description: "Memory system statistics",
		MIMEType:    "application/json",
	}, s.readStats)

	s.sdk.AddResource(&mcpsdk.Resource{
		URI:         "mnemos://capabilities",
		Name:        "Capabilities",
		Description: "Live mcp-memory-spec conformance: tiers and capability flags, bound to actual behaviour",
		MIMEType:    "application/json",
	}, s.readCapabilities)
}

// readCurrentSession serves the newest open session in the server's own
// project. Without a DefaultProject it falls back to the newest open
// session anywhere, which with parallel terminals is often another
// project's.
func (s *Server) readCurrentSession(ctx context.Context, req *mcpsdk.ReadResourceRequest) (*mcpsdk.ReadResourceResult, error) {
	var (
		sess *session.Session
		err  error
	)
	if identity, ok := access.IdentityFromContext(ctx); ok {
		sess, err = s.cfg.Sessions.Get(ctx, identity.SessionID)
		if err == nil && (sess.AgentID != identity.SubjectID || sess.Project != identity.ProjectID) {
			return nil, access.ErrDenied
		}
	} else if s.fixedAgentEnabled() {
		subject := s.cfg.FixedAgentID
		if task, ok := access.TrustedTaskFromContext(ctx); ok && task.Project == access.TaskProjectExplicitNone {
			// A trusted no-project task is personal-only: serve only the active
			// session opened on this connection, never fall back to a project
			// or another connection, and return null when inactive or ended.
			if err := requireNoProjectTask(ctx, subject); err != nil {
				return resourceJSON(req.Params.URI, map[string]any{"session": nil})
			}
			id := s.currentSession(req.Session)
			if id == "" || s.cfg.Memory == nil {
				return resourceJSON(req.Params.URI, map[string]any{"session": nil})
			}
			personalCtx := access.WithTrustedSubject(ctx, subject)
			personalCtx = access.WithPersonalScope(personalCtx, subject)
			ps, perr := s.cfg.Memory.GetPersonalSession(personalCtx, subject, id)
			if perr != nil {
				if errors.Is(perr, sql.ErrNoRows) || errors.Is(perr, memory.ErrNotFound) {
					return resourceJSON(req.Params.URI, map[string]any{"session": nil})
				}
				return nil, fmt.Errorf("current personal session: %w", perr)
			}
			if ps == nil || ps.ID != id || ps.OwnerID != subject || ps.EndedAt != nil {
				return resourceJSON(req.Params.URI, map[string]any{"session": nil})
			}
			return resourceJSON(req.Params.URI, &session.Session{
				ID: ps.ID, AgentID: ps.OwnerID, Goal: ps.Goal,
				Summary: ps.Summary, Reflection: ps.Reflection,
				Status: session.Status(ps.Status), OutcomeTags: ps.OutcomeTags,
				StartedAt: ps.StartedAt, EndedAt: ps.EndedAt,
			})
		}
		project, lookupErr := s.fixedLookupProject(ctx, req.Session)
		if lookupErr != nil {
			return resourceJSON(req.Params.URI, map[string]any{"session": nil})
		}
		if id := s.currentSession(req.Session); id != "" {
			sess, err = s.cfg.Sessions.Get(ctx, id)
		} else {
			sess, err = s.cfg.Sessions.Resolve(ctx, "", project)
		}
		if err == nil && (sess.AgentID != s.cfg.FixedAgentID || sess.Project != project) {
			sess, err = nil, session.ErrNotFound
		}
	} else if s.cfg.DefaultProject != "" {
		sess, err = s.cfg.Sessions.Resolve(ctx, "", s.cfg.DefaultProject)
	} else {
		sess, err = s.cfg.Sessions.Current(ctx, "")
	}
	if err != nil {
		if errors.Is(err, session.ErrNotFound) {
			return resourceJSON(req.Params.URI, map[string]any{"session": nil})
		}
		return nil, fmt.Errorf("current session: %w", err)
	}
	return resourceJSON(req.Params.URI, sess)
}

func (s *Server) readSkillsIndex(ctx context.Context, req *mcpsdk.ReadResourceRequest) (*mcpsdk.ReadResourceResult, error) {
	if s.fixedAgentEnabled() {
		project, err := s.fixedLookupProject(ctx, req.Session)
		if err != nil {
			return nil, err
		}
		ctx = s.withFixedScope(ctx, project)
	}
	list, err := s.cfg.Skills.List(ctx, "")
	if err != nil {
		return nil, err
	}
	slim := make([]map[string]any, 0, len(list))
	for _, sk := range list {
		slim = append(slim, map[string]any{
			"id":            sk.ID,
			"name":          sk.Name,
			"description":   sk.Description,
			"tags":          sk.Tags,
			"use_count":     sk.UseCount,
			"effectiveness": sk.Effectiveness,
			"version":       sk.Version,
		})
	}
	return resourceJSON(req.Params.URI, map[string]any{"skills": slim})
}

// readStats serves mnemos://stats. It renders through statsView, the same
// formatter the mnemos_stats tool uses, so neither surface can derive a
// statistic the other disagrees with.
func (s *Server) readStats(ctx context.Context, req *mcpsdk.ReadResourceRequest) (*mcpsdk.ReadResourceResult, error) {
	if access.Bound(ctx) || s.fixedAgentEnabled() {
		return nil, access.ErrDenied
	}
	st, err := s.cfg.Memory.Stats(ctx)
	if err != nil {
		return nil, err
	}
	return resourceJSON(req.Params.URI, s.statsView(ctx, st))
}

func (s *Server) readCapabilities(_ context.Context, req *mcpsdk.ReadResourceRequest) (*mcpsdk.ReadResourceResult, error) {
	return resourceJSON(req.Params.URI, s.cfg.Memory.Capabilities())
}

func resourceJSON(uri string, v any) (*mcpsdk.ReadResourceResult, error) {
	buf, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal resource: %w", err)
	}
	return &mcpsdk.ReadResourceResult{
		Contents: []*mcpsdk.ResourceContents{{
			URI:      uri,
			MIMEType: "application/json",
			Text:     string(buf),
		}},
	}, nil
}
