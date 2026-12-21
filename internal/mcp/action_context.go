package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/continuityflow"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/prewarm"
	"github.com/polyxmedia/mnemos/internal/safety"
	"github.com/polyxmedia/mnemos/internal/session"
)

const (
	maxActionCommandBytes = 4096
	maxActionPaths        = 32
	maxActionPathBytes    = 2048
	maxActionCues         = 3

	// Cue output budgets. Field budgets are measured in both runes and UTF-8
	// bytes; the combined array budget bounds the actual jsonResult pretty-
	// printed cues array slice (2-space indentation, top-level field) emitted
	// by search/session_start, not merely its compact encoding.
	maxActionCueTitleRunes    = 120
	maxActionCueTitleBytes    = 240
	maxActionCueReasonRunes   = 160
	maxActionCueReasonBytes   = 320
	maxActionCueReminderRunes = 160
	maxActionCueReminderBytes = 320
	maxActionCuesTotalBytes   = 2048
)

// actionContextArgs carries the caller's immediate action so cues can fire at
// the moment they apply. The raw values are used only for this lookup: they
// are never returned, persisted, or logged.
type actionContextArgs struct {
	Command string   `json:"command,omitempty" jsonschema:"optional real shell command about to run; matched against cmd: cues and never persisted or logged"`
	Paths   []string `json:"paths,omitempty" jsonschema:"optional project-relative file paths about to change; matched against path: cues and never persisted or logged"`
}

// actionContext is the validated, normalized lookup input. Keeping it separate
// from the wire struct avoids mutating the decoded request or echoing raw text.
type actionContext struct {
	command string
	paths   []string
}

func (a actionContext) empty() bool { return a.command == "" && len(a.paths) == 0 }

func normalizeActionContext(in *actionContextArgs) (actionContext, error) {
	if in == nil {
		return actionContext{}, nil
	}
	command := strings.TrimSpace(in.Command)
	if len(command) > maxActionCommandBytes || !utf8.ValidString(command) || strings.ContainsRune(command, 0) {
		return actionContext{}, fmt.Errorf("mcp: action_context.command is invalid or too long")
	}
	if len(in.Paths) > maxActionPaths {
		return actionContext{}, fmt.Errorf("mcp: action_context.paths exceeds %d entries", maxActionPaths)
	}
	seen := make(map[string]bool, len(in.Paths))
	var paths []string
	for _, raw := range in.Paths {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		if len(p) > maxActionPathBytes || !utf8.ValidString(p) || strings.ContainsRune(p, 0) {
			return actionContext{}, fmt.Errorf("mcp: action_context path is invalid or too long")
		}
		if filepath.IsAbs(p) || filepath.VolumeName(p) != "" {
			return actionContext{}, fmt.Errorf("mcp: action_context paths must be project-relative")
		}
		p = strings.ReplaceAll(p, "\\", "/")
		if strings.HasPrefix(p, "/") || strings.Contains(p, ":") || p == "~" || strings.HasPrefix(p, "~/") {
			return actionContext{}, fmt.Errorf("mcp: action_context paths must be project-relative")
		}
		// Reject traversal segments before cleaning: foo/../bar must not be
		// silently folded into bar and accepted as a different relative path.
		for _, segment := range strings.Split(p, "/") {
			if segment == ".." {
				return actionContext{}, fmt.Errorf("mcp: action_context paths must be project-relative")
			}
		}
		p = path.Clean(p)
		if p == "." || p == ".." || strings.HasPrefix(p, "../") || strings.HasPrefix(p, "/") {
			return actionContext{}, fmt.Errorf("mcp: action_context paths must be project-relative")
		}
		if !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
	}
	return actionContext{command: command, paths: paths}, nil
}

// continuityActionResponse keeps the continuity OpenResult envelope unchanged
// when no action_context was supplied; with action_context and a successful cue
// lookup it adds the separately marked cue list (including [] when nothing
// matched).
type continuityActionResponse struct {
	*continuityflow.OpenResult
	Cues []cueNotice `json:"cues"`
}

func openResultWithActionCues(out *continuityflow.OpenResult, action actionContext, cues []cueNotice) any {
	if action.empty() {
		return out
	}
	return continuityActionResponse{OpenResult: out, Cues: cues}
}

// cueNotice is the compact, separately marked reminder list returned by
// search/session_start. Reason names the cue that matched; Reminder is a
// bounded, safety-scanned excerpt of the matched memory itself (never the raw
// action text).
type cueNotice struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Reason   string `json:"reason"`
	Reminder string `json:"reminder,omitempty"`
}

// actionCues resolves the authoritative identity from ctx and enforces the
// capability required by the calling surface:
//   - search cues require Recall (same as search itself);
//   - session_start cues mirror prewarm.Build: Inject denial is an error, and
//     Recall denial yields no cue content.
//
// Managed callers must pass a context carrying the effective session policy.
func (s *Server) actionCues(ctx context.Context, agentID, project string, action actionContext, exclude map[string]bool, requireInject bool) ([]cueNotice, error) {
	out := make([]cueNotice, 0, maxActionCues)
	if action.empty() {
		return out, nil
	}
	readScope, readSubject, readProject, hasReadScope := memory.ReadScopeFromContext(ctx)
	if hasReadScope && readScope != "" && readScope != memory.ScopeProject {
		agentID, project = readSubject, readProject
		if requireInject {
			if !access.CapabilityAllowed(ctx, access.Inject) {
				return nil, fmt.Errorf("mcp: cue injection denied: %w", access.ErrDenied)
			}
		}
		if !access.CapabilityAllowed(ctx, access.Recall) {
			if requireInject {
				return out, nil
			}
			return nil, fmt.Errorf("mcp: cue recall denied: %w", access.ErrDenied)
		}
	} else if requireInject {
		resolvedAgent, resolvedProject, err := access.Scope(ctx, agentID, project, access.Inject)
		if err != nil {
			return nil, fmt.Errorf("mcp: cue injection denied: %w", err)
		}
		agentID, project = resolvedAgent, resolvedProject
		if _, _, err := access.Scope(ctx, agentID, project, access.Recall); err != nil {
			return out, nil
		}
	} else {
		resolvedAgent, resolvedProject, err := access.Scope(ctx, agentID, project, access.Recall)
		if err != nil {
			return nil, fmt.Errorf("mcp: cue recall denied: %w", err)
		}
		agentID, project = resolvedAgent, resolvedProject
	}
	if s.cfg.Cues == nil {
		return nil, fmt.Errorf("mcp: cue matching unavailable")
	}
	matchScope := readScope
	if !hasReadScope || readScope == memory.ScopeProject {
		matchScope = ""
	}
	matches, err := s.cfg.Cues.Match(ctx, memory.CueMatchInput{
		AgentID: agentID, Project: project, Scope: matchScope,
		Command: action.command, Paths: action.paths,
	})
	if err != nil {
		return nil, fmt.Errorf("mcp: cue match: %w", err)
	}
	scanner := safety.NewScanner()
	for _, m := range matches {
		if exclude[m.Observation.ID] || len(out) >= maxActionCues {
			continue
		}
		reason := "matched cue: " + strings.Join(m.Cues, ", ")
		out = append(out, cueNotice{
			ID:       m.Observation.ID,
			Title:    sanitizeCueText(scanner, m.Observation.Title, maxActionCueTitleRunes, maxActionCueTitleBytes),
			Reason:   sanitizeCueText(scanner, reason, maxActionCueReasonRunes, maxActionCueReasonBytes),
			Reminder: sanitizeCueText(scanner, compactCueText(m.Observation.Content), maxActionCueReminderRunes, maxActionCueReminderBytes),
		})
	}
	return trimCuesToTotalBudget(out), nil
}

func compactCueText(content string) string {
	return strings.Join(strings.Fields(content), " ")
}

// sanitizeCueText reuses the existing prompt-injection scanner: control/zero-
// width characters are stripped, the sanitised text is rescanned for merged
// tokens, high risk text gets the standard FLAGGED banner, and the final text
// is capped by both rune and byte budgets.
func sanitizeCueText(scanner *safety.Scanner, text string, maxRunes, maxBytes int) string {
	if text == "" {
		return ""
	}
	raw := scanner.Scan(text)
	cleaned := scanner.Scan(raw.Sanitised)
	findings := append(append([]safety.Finding{}, raw.Findings...), cleaned.Findings...)
	maxRisk := raw.MaxRisk
	if cleaned.MaxRisk > maxRisk {
		maxRisk = cleaned.MaxRisk
	}
	out := cleaned.Sanitised
	if out != "" && maxRisk >= safety.RiskHigh {
		out = safety.WrapFlagged(out, safety.Report{Findings: findings, MaxRisk: maxRisk})
	}
	return truncateCueText(out, maxRunes, maxBytes)
}

func truncateCueText(s string, maxRunes, maxBytes int) string {
	if maxRunes <= 0 || maxBytes <= 0 {
		return ""
	}
	if runes := []rune(s); len(runes) > maxRunes {
		s = string(runes[:maxRunes])
	}
	if len(s) > maxBytes {
		b := s[:maxBytes]
		for len(b) > 0 && !utf8.ValidString(b) {
			b = b[:len(b)-1]
		}
		s = b
	}
	return s
}

// marshalCuesArrayIndented returns the exact cues array slice as it appears in
// a jsonResult response (results.go uses json.MarshalIndent with two-space
// indentation). Cues are always a top-level field in search and session_start
// responses, so their array slice has one level of object indentation.
func marshalCuesArrayIndented(cues []cueNotice) ([]byte, error) {
	payload, err := json.MarshalIndent(struct {
		Cues []cueNotice `json:"cues"`
	}{Cues: cues}, "", "  ")
	if err != nil {
		return nil, err
	}
	start := bytes.IndexByte(payload, '[')
	end := bytes.LastIndexByte(payload, ']')
	if start < 0 || end < start {
		return nil, fmt.Errorf("mcp: cues array missing from encoded result")
	}
	return payload[start : end+1], nil
}

func indentedCuesArrayBytes(cues []cueNotice) (int, error) {
	raw, err := marshalCuesArrayIndented(cues)
	if err != nil {
		return 0, err
	}
	return len(raw), nil
}

// trimCuesToTotalBudget enforces the combined pretty-printed cues-array budget
// across up to three cue notices. It trims fields of the last notice first,
// preserving the earlier/higher-ranked reminders and their FLAGGED prefixes.
func trimCuesToTotalBudget(cues []cueNotice) []cueNotice {
	for len(cues) > 0 {
		size, err := indentedCuesArrayBytes(cues)
		if err != nil || size <= maxActionCuesTotalBytes {
			return cues
		}
		overflow := size - maxActionCuesTotalBytes
		last := &cues[len(cues)-1]
		if trimmed := trimCueTail(last.Reminder, overflow); trimmed != last.Reminder {
			last.Reminder = trimmed
			continue
		}
		if trimmed := trimCueTail(last.Reason, overflow); trimmed != last.Reason {
			last.Reason = trimmed
			continue
		}
		if trimmed := trimCueTail(last.Title, overflow); trimmed != last.Title {
			last.Title = trimmed
			continue
		}
		cues = cues[:len(cues)-1]
	}
	return cues
}

func trimCueTail(s string, drop int) string {
	if drop <= 0 || s == "" {
		return s
	}
	if drop >= len(s) {
		return ""
	}
	b := s[:len(s)-drop]
	for len(b) > 0 && !utf8.ValidString(b) {
		b = b[:len(b)-1]
	}
	return b
}

// sessionStartContinuityResponse attaches optional post-commit action cues to a
// continuity open result. The session receipt is already committed; any cue
// lookup failure degrades by returning the original result without cues rather
// than failing and inviting a duplicate session start.
func (s *Server) sessionStartContinuityResponse(ctx context.Context, base *continuityflow.OpenResult, agentID, project string, action actionContext, requireInject bool) any {
	if action.empty() {
		return base
	}
	cues, err := s.actionCues(ctx, agentID, project, action, nil, requireInject)
	if err != nil {
		return base
	}
	return openResultWithActionCues(base, action, cues)
}

// sessionStartLegacyResponse assembles the post-commit legacy session receipt
// and attaches optional cues with the same fail-closed degradation: cue lookup
// errors never remove the committed session receipt.
func (s *Server) sessionStartLegacyResponse(ctx context.Context, sess *session.Session, block *prewarm.Block, contextStatus string, agentID, project string, action actionContext, requireInject, includeContextStatus bool) map[string]any {
	resp := map[string]any{"session_id": sess.ID, "started_at": sess.StartedAt}
	if includeContextStatus {
		resp["context_status"] = contextStatus
	}
	if block != nil && block.Text != "" {
		resp["prewarm"] = map[string]any{
			"text": block.Text, "token_estimate": block.TokenEstimate,
			"section_count": len(block.Sections), "safety_risk": block.SafetyReport.MaxRisk.String(),
		}
	}
	if !action.empty() {
		if cues, err := s.actionCues(ctx, agentID, project, action, nil, requireInject); err == nil {
			resp["cues"] = cues
		}
	}
	return resp
}
