package prewarm

import (
	"context"
	"fmt"

	"github.com/polyxmedia/mnemos/internal/memory"
)

// TitleIndexReader is the read-only title catalogue consumed by index mode.
// It is kept separate from memory.Reader so ordinary prewarm fakes and
// existing push-mode callers retain their original contract.
type TitleIndexReader interface {
	ListTitleIndex(ctx context.Context, agentID, project string, limit int) ([]memory.Observation, error)
}

func stepTitleIndex(ctx context.Context, s *Service, req Request) (sectionDraft, error) {
	draft := sectionDraft{title: "memory titles (open with mnemos_get_many)"}
	reader, ok := s.obs.(TitleIndexReader)
	if !ok {
		return draft, fmt.Errorf("title index requires a title reader")
	}
	rows, err := reader.ListTitleIndex(ctx, req.AgentID, req.Project, 100)
	if err != nil {
		return draft, err
	}
	for _, o := range rows {
		// Full IDs are directly usable by the scoped core read tool. There
		// is one form per item: a title must never be partially rendered.
		line := fmt.Sprintf("- %s [%s] %s", o.ID, o.Type, oneLine(o.Title))
		if o.AgentID != "" && o.AgentID != req.AgentID {
			// Shared titles keep the original author visible alongside the
			// complete ID and title.
			line = fmt.Sprintf("- %s [%s] (%s) %s", o.ID, o.Type, o.AgentID, oneLine(o.Title))
		}
		draft.items = append(draft.items, renderItem{full: line, displayID: o.ID, safetyMaterial: o.Title})
	}
	return draft, nil
}
