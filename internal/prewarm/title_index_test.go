package prewarm_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/prewarm"
)

func TestTitleIndexScopePriorityAndWholeItemBudget(t *testing.T) {
	pw, mem, _, _, _ := newFixture(t)
	ctx := context.Background()
	save := func(agent, project, title string, importance int, pinned bool, tier memory.TrustTier) string {
		t.Helper()
		got, err := mem.Save(ctx, memory.SaveInput{AgentID: agent, Project: project, Title: title, Content: title + " body", Type: memory.TypeContext, Importance: importance, Pinned: pinned, TrustTier: tier})
		if err != nil {
			t.Fatal(err)
		}
		return got.Observation.ID
	}
	pinned := save("a", "p", "PINNED INDEX RULE", 9, true, memory.TrustCurated)
	current := save("a", "p", "CURRENT INDEX RULE", 8, false, memory.TrustCurated)
	global := save("a", "", "GLOBAL INDEX RULE", 7, false, memory.TrustCurated)
	save("a", "other", "OTHER PROJECT SECRET", 10, false, memory.TrustCurated)
	save("other", "p", "OTHER AGENT SECRET", 10, false, memory.TrustCurated)
	save("a", "p", "RAW SECRET", 10, false, memory.TrustRaw)
	future := time.Now().UTC().Add(time.Hour)
	if _, err := mem.Save(ctx, memory.SaveInput{AgentID: "a", Project: "p", Title: "FUTURE TITLE",
		Content: "A rule becoming effective later", Type: memory.TypeContext, ValidFrom: &future}); err != nil {
		t.Fatal(err)
	}
	block, err := pw.Build(ctx, prewarm.Request{Mode: prewarm.ModeSessionStart, Index: true, AgentID: "a", Project: "p", MaxTokens: 1000})
	if err != nil {
		t.Fatal(err)
	}
	for _, wanted := range []string{pinned, current, global} {
		if !strings.Contains(block.Text, wanted) {
			t.Errorf("missing title ID %s: %s", wanted, block.Text)
		}
	}
	for _, forbidden := range []string{"OTHER PROJECT SECRET", "OTHER AGENT SECRET", "RAW SECRET", "FUTURE TITLE"} {
		if strings.Contains(block.Text, forbidden) {
			t.Errorf("scope leaked %s: %s", forbidden, block.Text)
		}
	}
	if i, j := strings.Index(block.Text, "## core invariants"), strings.Index(block.Text, "## memory titles"); i < 0 || j < i {
		t.Errorf("index preceded pinned core: %s", block.Text)
	}
	if i, j := strings.Index(block.Text, current), strings.Index(block.Text, global); i < 0 || j < i {
		t.Errorf("global title preceded project title: %s", block.Text)
	}
	for _, ref := range block.Surfaced {
		if ref.ID == current || ref.ID == global {
			t.Errorf("title counted as body delivery: %+v", ref)
		}
	}

	// A high-priority title that cannot fit is omitted whole; the next
	// shorter item can still use the remaining budget.
	long := save("a", "p", strings.Repeat("oversized-title-", 80), 10, false, memory.TrustCurated)
	block, err = pw.Build(ctx, prewarm.Request{Mode: prewarm.ModeSessionStart, Index: true, AgentID: "a", Project: "p", MaxTokens: 100})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(block.Text, long) || strings.Contains(block.Text, "oversized-title-") {
		t.Errorf("partial long title: %s", block.Text)
	}
	if !strings.Contains(block.Text, current) {
		t.Errorf("short title starved by long title: %s", block.Text)
	}
}

func TestTitleIndexFollowsContinuitySource(t *testing.T) {
	pw, mem, _, _, _, current := continuityFixture(t)
	if _, err := mem.Save(context.Background(), memory.SaveInput{AgentID: "reader", Project: "api", Title: "INDEX AFTER SOURCE", Content: "read by ID", Type: memory.TypeContext}); err != nil {
		t.Fatal(err)
	}
	selected := selectedContinuity()
	selected.Source.Stale = true
	selected.Source.WorkspaceChanged = true
	req := continuityRequest(current, &selected)
	req.Index = true
	block, err := pw.Build(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	i, j := strings.Index(block.Text, "## session continuity"), strings.Index(block.Text, "## memory titles")
	if i < 0 || j < i {
		t.Fatalf("index preceded source or source omitted: %s", block.Text)
	}
	if !strings.Contains(block.Text[:j], "[stale]") || !strings.Contains(block.Text[:j], "[workspace_changed]") {
		t.Fatalf("source warnings did not precede index: %s", block.Text)
	}
}
