package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"fmt"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"strings"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/continuity"
	"github.com/polyxmedia/mnemos/internal/memory"
)

// continuityValidationMiddleware keeps SDK-generated strict schemas intact but
// translates their pre-handler tool errors into the explicit continuity wire
// contract. Business errors already carry that envelope and pass through.
func continuityValidationMiddleware(next mcpsdk.MethodHandler) mcpsdk.MethodHandler {
	return func(ctx context.Context, method string, request mcpsdk.Request) (mcpsdk.Result, error) {
		req, ok := request.(*mcpsdk.CallToolRequest)
		continuityCall := method == "tools/call" && ok && req != nil && req.Params != nil && isContinuityCall(req)
		if continuityCall && len(req.Params.Arguments) > continuity.MaxRequestBytes {
			res, _, err := continuityError(continuity.ErrValidation)
			return res, err
		}
		result, err := next(ctx, method, request)
		if err != nil || !continuityCall {
			return result, err
		}
		response, ok := result.(*mcpsdk.CallToolResult)
		if !ok || !response.IsError || hasContinuityErrorEnvelope(response) {
			return result, nil
		}
		// Do not echo SDK validation text: it may contain submitted field data.
		res, _, err := continuityError(continuity.ErrValidation)
		return res, err
	}
}

func isContinuityCall(req *mcpsdk.CallToolRequest) bool {
	switch req.Params.Name {
	case "mnemos_checkpoint", "mnemos_resume_context":
		return true
	case "mnemos_session_start":
		var fields map[string]json.RawMessage
		if json.Unmarshal(req.Params.Arguments, &fields) != nil {
			return false
		}
		value, present := fields["continuity"]
		return present && !bytes.Equal(bytes.TrimSpace(value), []byte("null"))
	default:
		return false
	}
}

func hasContinuityErrorEnvelope(result *mcpsdk.CallToolResult) bool {
	for _, content := range result.Content {
		text, ok := content.(*mcpsdk.TextContent)
		if !ok {
			continue
		}
		var body struct {
			ProtocolVersion int    `json:"protocol_version"`
			Code            string `json:"code"`
		}
		if json.Unmarshal([]byte(text.Text), &body) == nil && body.ProtocolVersion == 1 && body.Code != "" {
			return true
		}
	}
	return false
}

// checkpointArgs deliberately excludes server-sampled payload metadata from the
// generated write schema. Read responses keep the complete domain Payload.
type checkpointArgs struct {
	ProtocolVersion  int                `json:"protocol_version"`
	AgentID          string             `json:"agent_id,omitempty"`
	CWD              string             `json:"cwd,omitempty"`
	WorkspaceRoot    string             `json:"workspace_root,omitempty"`
	Project          string             `json:"project,omitempty" jsonschema:"optional project label; when supplied it must match the session's bound project"`
	SessionID        string             `json:"session_id"`
	Action           string             `json:"action"`
	ExpectedRevision *int64             `json:"expected_revision"`
	RequestID        string             `json:"request_id"`
	Visibility       string             `json:"visibility,omitempty"`
	Scope            string             `json:"scope,omitempty" jsonschema:"optional explicit scope: personal (requires trusted subject and explicit per-task no-project state; owner-only checkpoint, no project) or project (requires project); omitted keeps legacy continuity behavior"`
	Payload          *checkpointPayload `json:"payload,omitempty"`
}

type checkpointPayload struct {
	Task       string                 `json:"task"`
	State      string                 `json:"state"`
	Summary    string                 `json:"summary"`
	NextSteps  []string               `json:"next_steps,omitempty"`
	Blockers   []string               `json:"blockers,omitempty"`
	References []continuity.Reference `json:"references,omitempty"`
}

func (in checkpointArgs) input() continuity.CheckpointInput {
	out := continuity.CheckpointInput{
		ProtocolVersion: in.ProtocolVersion, AgentID: in.AgentID, CWD: in.CWD,
		WorkspaceRoot: in.WorkspaceRoot, SessionID: in.SessionID, Action: in.Action,
		ExpectedRevision: in.ExpectedRevision, RequestID: in.RequestID, Visibility: in.Visibility,
	}
	if in.Payload != nil {
		out.Payload = &continuity.Payload{
			Task: in.Payload.Task, State: in.Payload.State, Summary: in.Payload.Summary,
			NextSteps: in.Payload.NextSteps, Blockers: in.Payload.Blockers, References: in.Payload.References,
		}
	}
	return out
}

func (s *Server) handleCheckpoint(ctx context.Context, req *mcpsdk.CallToolRequest, in checkpointArgs) (*mcpsdk.CallToolResult, any, error) {
	scope, err := toolScope(in.Scope)
	if err != nil {
		return scopeContinuityError(err)
	}
	if scope == memory.ScopePersonal {
		if req != nil && req.Params != nil {
			if err := continuity.DecodeJSON(req.Params.Arguments, &in); err != nil {
				return continuityError(err)
			}
		}
		return s.handlePersonalCheckpoint(ctx, req, in)
	}
	if scope != "" && scope != memory.ScopeProject {
		return scopeContinuityError(fmt.Errorf("%w: scope is not valid for checkpoints", access.ErrDenied))
	}
	if scope == memory.ScopeProject && (strings.TrimSpace(in.Project) == "" || in.Project == "*") {
		return scopeContinuityError(fmt.Errorf("%w: project scope requires an explicit project", access.ErrDenied))
	}
	if s.cfg.Continuity == nil {
		return continuityError(continuity.ErrUnsupported)
	}
	if req != nil && req.Params != nil {
		if err := continuity.DecodeJSON(req.Params.Arguments, &in); err != nil {
			return continuityError(err)
		}
	}
	if err := s.applyFixedAgent(&in.AgentID); err != nil {
		return continuityFixedConflict()
	}
	if err := s.validateCallAgentIDs(req); err != nil {
		return continuityFixedConflict()
	}
	if s.fixedAgentEnabled() {
		if _, err := s.verifyFixedSessionProject(ctx, req, in.SessionID, in.Project); err != nil {
			return continuityFixedUnavailable()
		}
	}
	if err := validateBoundContinuity(ctx, in.AgentID, in.SessionID, in.CWD, in.WorkspaceRoot); err != nil {
		return continuityError(err)
	}
	if identity, ok := access.IdentityFromContext(ctx); ok {
		in.AgentID = identity.SubjectID
	}
	out, err := s.cfg.Continuity.Checkpoint(ctx, in.input())
	if err != nil {
		return continuityError(err)
	}
	return continuityResult(out)
}

func (s *Server) handleResumeContext(ctx context.Context, req *mcpsdk.CallToolRequest, in continuity.ContextInput) (*mcpsdk.CallToolResult, any, error) {
	scope, err := toolScope(in.Scope)
	if err != nil {
		return scopeContinuityError(err)
	}
	if scope == memory.ScopePersonal {
		if req != nil && req.Params != nil {
			if err := continuity.DecodeJSON(req.Params.Arguments, &in); err != nil {
				return continuityError(err)
			}
		}
		return s.handlePersonalResumeContext(ctx, req, in)
	}
	if scope != "" && scope != memory.ScopeProject {
		return scopeContinuityError(fmt.Errorf("%w: scope is not valid for resume", access.ErrDenied))
	}
	if scope == memory.ScopeProject && (strings.TrimSpace(in.Project) == "" || in.Project == "*") {
		return scopeContinuityError(fmt.Errorf("%w: project scope requires an explicit project", access.ErrDenied))
	}
	if s.cfg.Continuity == nil {
		return continuityError(continuity.ErrUnsupported)
	}
	if req != nil && req.Params != nil {
		if err := continuity.DecodeJSON(req.Params.Arguments, &in); err != nil {
			return continuityError(err)
		}
	}
	if err := s.applyFixedAgent(&in.AgentID); err != nil {
		return continuityFixedConflict()
	}
	if err := s.validateCallAgentIDs(req); err != nil {
		return continuityFixedConflict()
	}
	if s.fixedAgentEnabled() {
		sess, err := s.verifyFixedSessionProject(ctx, req, in.SessionID, in.Project)
		if err != nil {
			return continuityFixedUnavailable()
		}
		ctx = s.withFixedScope(ctx, sess.Project)
	}
	if err := validateBoundContinuity(ctx, in.AgentID, in.SessionID, in.CWD, in.WorkspaceRoot); err != nil {
		return continuityError(err)
	}
	if identity, ok := access.IdentityFromContext(ctx); ok {
		if err := access.Enforce(ctx, identity.SubjectID, identity.ProjectID, access.Recall); err != nil {
			return continuityError(err)
		}
		in.AgentID = identity.SubjectID
	}
	out, err := s.cfg.Continuity.Context(ctx, in)
	if err != nil {
		return continuityError(err)
	}
	return continuityResult(out)
}

func validateBoundContinuity(ctx context.Context, subjectID, sessionID, cwd, workspaceRoot string) error {
	identity, bound := access.IdentityFromContext(ctx)
	if !bound {
		return nil
	}
	if sessionID != identity.SessionID || (subjectID != "" && subjectID != identity.SubjectID) || cwd == "" {
		return access.ErrDenied
	}
	workspace, err := (continuity.LocalResolver{}).Resolve(ctx, cwd, workspaceRoot)
	if err != nil || workspace.Key != identity.WorkspaceID {
		return access.ErrDenied
	}
	return nil
}

func continuityResult(out any) (*mcpsdk.CallToolResult, any, error) {
	// Compact encoding preserves the complete JSON byte budget returned by core.
	buf, err := json.Marshal(out)
	if err != nil {
		return nil, nil, err
	}
	return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: string(buf)}}, StructuredContent: out}, nil, nil
}

func continuityError(err error) (*mcpsdk.CallToolResult, any, error) {
	code := continuity.ErrorCode(err)
	if errors.Is(err, access.ErrDenied) {
		code = "denied"
	}
	body := map[string]any{"protocol_version": 1, "code": code, "error": "continuity request failed: " + code}
	var detail *continuity.Error
	if errors.As(err, &detail) {
		body["error"] = detail.Message
		if detail.CurrentRevision != nil {
			body["current_revision"] = *detail.CurrentRevision
		}
	}
	res, _, marshalErr := continuityResult(body)
	if marshalErr != nil {
		return nil, nil, marshalErr
	}
	res.IsError = true
	return res, nil, nil
}
