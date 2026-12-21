package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/continuity"
	"github.com/polyxmedia/mnemos/internal/memory"
)

func scopeContinuityError(err error) (*mcpsdk.CallToolResult, any, error) {
	code := "validation"
	if errors.Is(err, access.ErrDenied) {
		code = "denied"
	}
	return continuityError(&continuity.Error{Code: code, Message: "request denied or invalid for scope", Cause: err})
}

func (s *Server) handlePersonalCheckpoint(ctx context.Context, req *mcpsdk.CallToolRequest, in checkpointArgs) (*mcpsdk.CallToolResult, any, error) {
	if strings.TrimSpace(in.Project) != "" || in.Project == "*" {
		return scopeContinuityError(fmt.Errorf("%w: personal checkpoint cannot carry project", access.ErrDenied))
	}
	if s.cfg.Memory == nil {
		return continuityError(continuity.ErrUnavailable)
	}
	if err := s.applyFixedAgent(&in.AgentID); err != nil {
		return continuityFixedConflict()
	}
	if err := s.validateCallAgentIDs(req); err != nil {
		return continuityFixedConflict()
	}
	subject, err := s.scopeSubject(ctx, in.AgentID)
	if err != nil {
		return scopeContinuityError(err)
	}
	if err := requireNoProjectTask(ctx, subject); err != nil {
		return scopeContinuityError(err)
	}
	ctx = access.WithTrustedSubject(ctx, subject)
	ctx = access.WithPersonalScope(ctx, subject)
	if in.ProtocolVersion != continuity.ProtocolVersion || strings.TrimSpace(in.SessionID) == "" || len(in.SessionID) > 256 || strings.TrimSpace(in.RequestID) == "" || len(in.RequestID) > 128 || in.ExpectedRevision == nil || *in.ExpectedRevision < 0 {
		return continuityError(&continuity.Error{Code: "validation", Message: "invalid personal checkpoint identity or revision", Cause: continuity.ErrValidation})
	}
	if in.Visibility == "" {
		in.Visibility = "owner"
	}
	if in.Visibility != "owner" {
		return continuityError(&continuity.Error{Code: "validation", Message: "personal checkpoints are owner-only", Cause: continuity.ErrValidation})
	}
	if strings.TrimSpace(in.CWD) != "" || strings.TrimSpace(in.WorkspaceRoot) != "" {
		return continuityError(&continuity.Error{Code: "validation", Message: "personal checkpoints have no workspace binding", Cause: continuity.ErrValidation})
	}
	if _, err := s.cfg.Memory.GetPersonalSession(ctx, subject, in.SessionID); err != nil {
		return scopeContinuityError(fmt.Errorf("%w: personal session is not owned by subject", access.ErrDenied))
	}
	var payload *string
	switch in.Action {
	case "save":
		if in.Payload == nil {
			return continuityError(&continuity.Error{Code: "validation", Message: "save requires payload", Cause: continuity.ErrValidation})
		}
		raw, err := json.Marshal(in.input().Payload)
		if err != nil || len(raw) > continuity.MaxPayloadBytes {
			return continuityError(&continuity.Error{Code: "validation", Message: "checkpoint payload exceeds byte budget", Cause: continuity.ErrValidation})
		}
		text := string(raw)
		payload = &text
	case "clear":
		if in.Payload != nil {
			return continuityError(&continuity.Error{Code: "validation", Message: "clear accepts no payload", Cause: continuity.ErrValidation})
		}
	default:
		return continuityError(&continuity.Error{Code: "validation", Message: "invalid checkpoint action", Cause: continuity.ErrValidation})
	}
	rawHash, _ := json.Marshal(struct {
		Scope            string
		ProtocolVersion  int
		SessionID        string
		Action           string
		ExpectedRevision *int64
		Visibility       string
		Payload          *string
	}{"personal", continuity.ProtocolVersion, in.SessionID, in.Action, in.ExpectedRevision, in.Visibility, payload})
	sum := sha256.Sum256(rawHash)
	requestHash := hex.EncodeToString(sum[:])
	rev, applied, replayed, err := s.cfg.Memory.SavePersonalCheckpoint(ctx, subject, in.SessionID, *in.ExpectedRevision, in.RequestID, requestHash, payload)
	if err != nil {
		if errors.Is(err, memory.ErrPersonalCheckpointConflict) {
			return continuityError(&continuity.Error{Code: "conflict", Message: "personal checkpoint revision or request conflict", Cause: continuity.ErrConflict})
		}
		return continuityError(&continuity.Error{Code: "unavailable", Message: "personal checkpoint unavailable", Cause: continuity.ErrUnavailable})
	}
	status := "applied"
	if replayed || !applied {
		status = "replayed"
	}
	return continuityResult(&continuity.CheckpointResult{ProtocolVersion: 1, Status: status, SessionID: in.SessionID, Revision: rev, UpdatedAt: time.Now().UTC()})
}

func (s *Server) handlePersonalResumeContext(ctx context.Context, req *mcpsdk.CallToolRequest, in continuity.ContextInput) (*mcpsdk.CallToolResult, any, error) {
	if strings.TrimSpace(in.Project) != "" || in.Project == "*" {
		return scopeContinuityError(fmt.Errorf("%w: personal resume cannot carry project", access.ErrDenied))
	}
	if strings.TrimSpace(in.CWD) != "" || strings.TrimSpace(in.WorkspaceRoot) != "" {
		return continuityError(&continuity.Error{Code: "validation", Message: "personal continuity has no workspace binding", Cause: continuity.ErrValidation})
	}
	if s.cfg.Memory == nil {
		return continuityError(continuity.ErrUnavailable)
	}
	if err := s.applyFixedAgent(&in.AgentID); err != nil {
		return continuityFixedConflict()
	}
	if err := s.validateCallAgentIDs(req); err != nil {
		return continuityFixedConflict()
	}
	subject, err := s.scopeSubject(ctx, in.AgentID)
	if err != nil {
		return scopeContinuityError(err)
	}
	if err := requireNoProjectTask(ctx, subject); err != nil {
		return scopeContinuityError(err)
	}
	ctx = access.WithTrustedSubject(ctx, subject)
	ctx = access.WithPersonalScope(ctx, subject)
	if strings.TrimSpace(in.SessionID) == "" || len(in.SessionID) > 256 {
		return continuityError(&continuity.Error{Code: "validation", Message: "exact current personal session required", Cause: continuity.ErrValidation})
	}
	maxBytes := in.MaxBytes
	if maxBytes == 0 {
		maxBytes = continuity.DefaultResponseBytes
	}
	if maxBytes < 1 || maxBytes > continuity.MaxResponseBytes {
		return continuityError(&continuity.Error{Code: "validation", Message: "max_bytes out of range", Cause: continuity.ErrValidation})
	}
	if _, err := s.cfg.Memory.GetPersonalSession(ctx, subject, in.SessionID); err != nil {
		return scopeContinuityError(fmt.Errorf("%w: personal session is not owned by subject", access.ErrDenied))
	}
	cp, err := s.cfg.Memory.GetPersonalCheckpoint(ctx, subject, in.SessionID)
	out := &continuity.ContextResult{ProtocolVersion: 1, Status: "none", MaxBytes: maxBytes}
	if err != nil || cp == nil {
		return continuityResult(out)
	}
	if cp.Payload == nil {
		out.Status = "cleared"
		return continuityResult(out)
	}
	var payload continuity.Payload
	if err := json.Unmarshal([]byte(*cp.Payload), &payload); err != nil {
		return continuityError(&continuity.Error{Code: "unavailable", Message: "personal checkpoint unavailable", Cause: continuity.ErrUnavailable})
	}
	src := continuity.Source{
		SourceKind: "checkpoint", SessionID: in.SessionID, Revision: cp.Revision,
		AgentID: subject, RecordedAt: cp.UpdatedAt, Visibility: "owner",
		Payload: &payload, Stale: time.Since(cp.UpdatedAt) > 24*time.Hour, WorkspaceUnknown: true,
	}
	if encoded, err := json.Marshal(&src); err == nil && len(encoded)+128 > maxBytes {
		src.Payload = nil
		out.OmittedForSize = 1
		out.BytesReturned = maxBytes
	} else if err == nil {
		out.BytesReturned = len(encoded)
	}
	out.Status = "candidates"
	out.Candidates = []continuity.Source{src}
	if in.SourceSessionID != "" {
		if in.SourceSessionID != in.SessionID {
			return continuityError(&continuity.Error{Code: "unavailable", Message: "source session unavailable", Cause: continuity.ErrUnavailable})
		}
		out.Status = "selected"
		out.Source = &src
	}
	return continuityResult(out)
}
