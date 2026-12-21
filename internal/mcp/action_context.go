package mcp

import (
	"context"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/polyxmedia/mnemos/internal/continuityflow"
	"github.com/polyxmedia/mnemos/internal/memory"
)

const (
	maxActionCommandBytes = 4096
	maxActionPaths        = 32
	maxActionPathBytes    = 2048
	maxActionCues         = 3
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
// when no action_context was supplied; with action_context it adds the
// separately marked cue list (including [] when nothing matched).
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
// bounded excerpt of the matched memory itself (never the raw action text).
type cueNotice struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Reason   string `json:"reason"`
	Reminder string `json:"reminder,omitempty"`
}

func (s *Server) actionCues(ctx context.Context, agentID, project string, action actionContext, exclude map[string]bool) ([]cueNotice, error) {
	out := make([]cueNotice, 0, maxActionCues)
	if action.empty() {
		return out, nil
	}
	if s.cfg.Cues == nil {
		return nil, fmt.Errorf("mcp: cue matching unavailable")
	}
	matches, err := s.cfg.Cues.Match(ctx, memory.CueMatchInput{
		AgentID: agentID, Project: project,
		Command: action.command, Paths: action.paths,
	})
	if err != nil {
		return nil, fmt.Errorf("mcp: cue match: %w", err)
	}
	for _, m := range matches {
		if exclude[m.Observation.ID] || len(out) >= maxActionCues {
			continue
		}
		out = append(out, cueNotice{
			ID: m.Observation.ID, Title: m.Observation.Title,
			Reason:   "matched cue: " + strings.Join(m.Cues, ", "),
			Reminder: cueReminder(m.Observation.Content),
		})
	}
	return out, nil
}

func cueReminder(content string) string {
	fields := strings.Fields(content)
	if len(fields) == 0 {
		return ""
	}
	joined := strings.Join(fields, " ")
	runes := []rune(joined)
	if len(runes) > 160 {
		return string(runes[:160]) + "..."
	}
	return joined
}
