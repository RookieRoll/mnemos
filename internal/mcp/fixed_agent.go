package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/continuity"
	"github.com/polyxmedia/mnemos/internal/session"
)

var errFixedAgentConflict = errors.New("mcp: fixed agent_id conflict")
var errFixedScopeUnavailable = errors.New("mcp: fixed agent scope unavailable")

func (s *Server) fixedAgentEnabled() bool { return s.cfg.FixedAgentID != "" }

// applyFixedAgent validates decoded request agent_id fields against the fixed
// identity and fills omitted or empty fields with it.
func (s *Server) applyFixedAgent(fields ...*string) error {
	if !s.fixedAgentEnabled() {
		return nil
	}
	for _, field := range fields {
		if field != nil && *field != "" && *field != s.cfg.FixedAgentID {
			return fmt.Errorf("%w: request agent_id %q does not match configured fixed_agent_id %q", errFixedAgentConflict, *field, s.cfg.FixedAgentID)
		}
	}
	for _, field := range fields {
		if field != nil {
			*field = s.cfg.FixedAgentID
		}
	}
	return nil
}

func continuityFixedConflict() (*mcpsdk.CallToolResult, any, error) {
	return continuityError(&continuity.Error{Code: "conflict", Message: "fixed agent_id conflict", Cause: continuity.ErrConflict})
}

func continuityFixedUnavailable() (*mcpsdk.CallToolResult, any, error) {
	return continuityError(continuity.ErrUnavailable)
}

func (s *Server) withFixedScope(ctx context.Context, project string) context.Context {
	if !s.fixedAgentEnabled() {
		return ctx
	}
	return access.WithFixedScope(ctx, s.cfg.FixedAgentID, project)
}

// fixedResolvedProject applies the existing project resolution rules and
// rejects an unresolvable project in fixed standalone mode.
func (s *Server) fixedResolvedProject(project string, write bool) (string, error) {
	if s.fixedAgentEnabled() && s.cfg.FixedHTTP {
		if write && project == GlobalProject {
			return "", fmt.Errorf("%w: project is required", errFixedScopeUnavailable)
		}
		if strings.TrimSpace(project) == "" {
			return "", fmt.Errorf("%w: project is required", errFixedScopeUnavailable)
		}
		return project, nil
	}
	if write {
		project = s.writeProject(project)
	} else if project == "" {
		project = s.cfg.DefaultProject
	}
	if s.fixedAgentEnabled() && strings.TrimSpace(project) == "" {
		return "", fmt.Errorf("%w: project is required", errFixedScopeUnavailable)
	}
	return project, nil
}

// validateFixedWriteSession enforces fixed-identity session consistency for
// the three write tools: when a fixed Bot supplies session_id, that session
// must exist, belong to the fixed Bot and be bound to the same project as the
// write target. Omitted session_id remains valid; managed identity sessions
// are additionally checked by memory.Service.Save.
func (s *Server) validateFixedWriteSession(ctx context.Context, sessionID, project string) error {
	if !s.fixedAgentEnabled() {
		return nil
	}
	if strings.TrimSpace(project) == "" || project == GlobalProject {
		return fmt.Errorf("%w: project is required", errFixedScopeUnavailable)
	}
	if strings.TrimSpace(sessionID) == "" {
		return nil
	}
	if s.cfg.Sessions == nil {
		return errFixedScopeUnavailable
	}
	sess, err := s.cfg.Sessions.Get(ctx, sessionID)
	if err != nil || sess == nil || sess.AgentID != s.cfg.FixedAgentID || sess.Project != project {
		return errFixedScopeUnavailable
	}
	return nil
}

func isWriteToolName(name string) bool {
	switch name {
	case "mnemos_save", "mnemos_correct", "mnemos_convention":
		return true
	}
	return false
}

func (s *Server) fixedLookupProject(ctx context.Context, connection *mcpsdk.ServerSession) (string, error) {
	if !s.fixedAgentEnabled() {
		return "", nil
	}
	if s.cfg.Sessions != nil && connection != nil {
		if id := s.currentSession(connection); id != "" {
			sess, err := s.cfg.Sessions.Get(ctx, id)
			if err != nil || sess.AgentID != s.cfg.FixedAgentID || strings.TrimSpace(sess.Project) == "" {
				return "", errFixedScopeUnavailable
			}
			return sess.Project, nil
		}
	}
	if s.cfg.FixedHTTP || strings.TrimSpace(s.cfg.DefaultProject) == "" {
		return "", errFixedScopeUnavailable
	}
	return s.cfg.DefaultProject, nil
}

func (s *Server) fixedLookupProjectForCall(ctx context.Context, req *mcpsdk.CallToolRequest) (string, error) {
	var connection *mcpsdk.ServerSession
	if req != nil {
		connection = req.Session
	}
	return s.fixedLookupProject(ctx, connection)
}

func (s *Server) verifyFixedSession(ctx context.Context, req *mcpsdk.CallToolRequest, sessionID string) (*session.Session, error) {
	return s.verifyFixedSessionProject(ctx, req, sessionID, "")
}

func (s *Server) verifyFixedSessionProject(ctx context.Context, req *mcpsdk.CallToolRequest, sessionID, explicitProject string) (*session.Session, error) {
	if !s.fixedAgentEnabled() {
		return nil, nil
	}
	if s.cfg.Sessions == nil || sessionID == "" {
		return nil, errFixedScopeUnavailable
	}
	sess, err := s.cfg.Sessions.Get(ctx, sessionID)
	if err != nil || sess.AgentID != s.cfg.FixedAgentID || strings.TrimSpace(sess.Project) == "" {
		return nil, errFixedScopeUnavailable
	}
	if strings.TrimSpace(explicitProject) != "" && explicitProject != sess.Project {
		return nil, errFixedScopeUnavailable
	}
	if s.cfg.FixedHTTP {
		// Reconnect may lose the MCP transport session; ownership is proven by
		// the real session row belonging to this fixed Bot ID.
		return sess, nil
	}
	project, err := s.fixedLookupProjectForCall(ctx, req)
	if err != nil || sess.Project != project {
		return nil, errFixedScopeUnavailable
	}
	return sess, nil
}

// modernCallResult adds the resultType that protocol >= 2026-07-28 requires.
// The SDK sets it in Server.callTool, so a middleware that short-circuits
// tools/call must supply it on the wire itself.
type modernCallResult struct {
	mcpsdk.ResultBase
	Content           []mcpsdk.Content `json:"content"`
	StructuredContent any              `json:"structuredContent,omitempty"`
	IsError           bool             `json:"isError,omitempty"`
	ResultType        string           `json:"resultType,omitempty"`
}

func fixedModernResult(req *mcpsdk.CallToolRequest, res *mcpsdk.CallToolResult) mcpsdk.Result {
	if res == nil || req == nil || req.Params == nil {
		return res
	}
	version, _ := req.Params.GetMeta()[mcpsdk.MetaKeyProtocolVersion].(string)
	if version < "2026-07-28" {
		return res
	}
	return &modernCallResult{
		Content:           res.Content,
		StructuredContent: res.StructuredContent,
		IsError:           res.IsError,
		ResultType:        "complete",
	}
}

// fixedAgentRequestMiddleware rejects any submitted agent_id field that
// conflicts with the configured fixed identity before handler decoding.
func (s *Server) fixedAgentRequestMiddleware(next mcpsdk.MethodHandler) mcpsdk.MethodHandler {
	if !s.fixedAgentEnabled() {
		return next
	}
	return func(ctx context.Context, method string, request mcpsdk.Request) (mcpsdk.Result, error) {
		if method == "tools/call" {
			if req, ok := request.(*mcpsdk.CallToolRequest); ok && req != nil && req.Params != nil && len(req.Params.Arguments) > 0 {
				if err := s.validateRawAgentIDs(req.Params.Arguments); err != nil {
					if isWriteToolName(req.Params.Name) && s.cfg.Memory != nil {
						s.cfg.Memory.RecordWriteRejected(0, err)
					}
					if isContinuityCall(req) {
						res, _, _ := continuityError(&continuity.Error{Code: "conflict", Message: "fixed agent_id conflict", Cause: continuity.ErrConflict})
						return fixedModernResult(req, res), nil
					}
					res := &mcpsdk.CallToolResult{}
					res.SetError(err)
					return fixedModernResult(req, res), nil
				}
			}
		}
		return next(ctx, method, request)
	}
}

func (s *Server) validateCallAgentIDs(req *mcpsdk.CallToolRequest) error {
	if !s.fixedAgentEnabled() || req == nil || req.Params == nil || len(req.Params.Arguments) == 0 {
		return nil
	}
	return s.validateRawAgentIDs(req.Params.Arguments)
}

func (s *Server) validateRawAgentIDs(raw json.RawMessage) error {
	var value any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&value); err != nil {
		return nil
	}
	return s.scanAgentIDs(value)
}

func (s *Server) scanAgentIDs(value any) error {
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			if key == "agent_id" {
				switch id := child.(type) {
				case nil:
				case string:
					if id != "" && id != s.cfg.FixedAgentID {
						return fmt.Errorf("%w: request agent_id %q does not match configured fixed_agent_id %q", errFixedAgentConflict, id, s.cfg.FixedAgentID)
					}
				default:
					return fmt.Errorf("%w: request agent_id must be a string", errFixedAgentConflict)
				}
			}
			if err := s.scanAgentIDs(child); err != nil {
				return err
			}
		}
	case []any:
		for _, child := range v {
			if err := s.scanAgentIDs(child); err != nil {
				return err
			}
		}
	}
	return nil
}
