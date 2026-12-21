package prewarm_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/prewarm"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func TestScopePrewarmPinnedTitleIndexCuesAndIsolation(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "scope-prewarm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	svc := memory.NewService(memory.Config{
		Store: db.Observations(),
		Verification: memory.VerificationConfig{
			Enabled: true, Reviewers: map[string][]string{"proj-a": {"reviewer"}},
		},
		GlobalPublication: memory.GlobalPublicationConfig{
			Enabled: true, Approvers: map[string][]string{"proj-a": {"publisher"}},
		},
	})
	ctxA := access.WithFixedScope(ctx, "bot-a", "proj-a")
	ctxAP := access.WithTrustedPersonalTask(ctx, "bot-a")
	ctxBP := access.WithTrustedPersonalTask(ctx, "bot-b")
	ctxReview := access.WithFixedScope(ctx, "reviewer", "proj-a")
	ctxPublisher := access.WithFixedScope(ctx, "publisher", "proj-a")

	personal, err := svc.Save(ctxAP, memory.SaveInput{
		Scope: memory.ScopePersonal, Title: "PERSONAL PIN", Content: "personal pin body", Type: memory.TypePattern,
		Pinned: true, Cues: []string{"cmd:personal-cue"},
	})
	if err != nil {
		t.Fatal(err)
	}
	project, err := svc.Save(ctxA, memory.SaveInput{
		Scope: memory.ScopeProject, Project: "proj-a", Title: "PROJECT PIN", Content: "project pin body", Type: memory.TypeDecision,
		Pinned: true, Cues: []string{"cmd:project-cue"}, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
	})
	if err != nil {
		t.Fatal(err)
	}
	global, err := svc.Save(ctxA, memory.SaveInput{
		Scope: memory.ScopeProject, Project: "proj-a", Title: "GLOBAL PIN", Content: "global pin body", Type: memory.TypeDecision,
		Pinned: true, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.VerifyObservation(ctxReview, memory.VerifyInput{
		ObservationID: global.Observation.ID, Project: "proj-a", ReviewerID: "reviewer",
		Decision: memory.VerificationApprove, Reason: "checked", EventKey: "v-global", ExpectedRevision: 0,
	}); err != nil {
		t.Fatal(err)
	}
	grant, _, err := svc.ApplyGlobalPublication(ctxA, memory.GlobalPublicationInput{
		ObservationID: global.Observation.ID, Project: "proj-a", AudienceSubject: "bot-a",
		ApplicableProject: "proj-a", ValidUntil: time.Now().UTC().Add(time.Hour), EventKey: "g-global",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.ApproveGlobalPublication(ctxPublisher, memory.GlobalApprovalInput{GrantID: grant.ID, Basis: "reviewed", EventKey: "a-global"}); err != nil {
		t.Fatal(err)
	}
	pw := prewarm.NewService(prewarm.Config{
		Observations: db.Observations(), Sessions: db.Sessions(), Skills: db.Skills(), Touches: db.Touches(),
	})
	// Personal prewarm: only owner personal pins and title index; project/global excluded.
	personalCtx := memory.WithReadScope(ctxAP, memory.ScopePersonal, "bot-a", "")
	block, err := pw.Build(personalCtx, prewarm.Request{Index: true})
	if err != nil {
		t.Fatalf("personal prewarm: %v", err)
	}
	if !strings.Contains(block.Text, "PERSONAL PIN") || !strings.Contains(block.Text, "personal pin body") {
		t.Fatalf("personal prewarm missing personal pin: %s", block.Text)
	}
	for _, forbidden := range []string{"PROJECT PIN", "GLOBAL PIN", "project pin body", "global pin body"} {
		if strings.Contains(block.Text, forbidden) {
			t.Fatalf("personal prewarm leaked %s: %s", forbidden, block.Text)
		}
	}
	// Other subject personal prewarm does not see bot-a personal pin.
	otherCtx := memory.WithReadScope(ctxBP, memory.ScopePersonal, "bot-b", "")
	otherBlock, err := pw.Build(otherCtx, prewarm.Request{Index: true})
	if err != nil {
		t.Fatalf("other personal prewarm: %v", err)
	}
	if strings.Contains(otherBlock.Text, "PERSONAL PIN") {
		t.Fatalf("other subject personal prewarm leaked: %s", otherBlock.Text)
	}
	// Combined prewarm with fixed shared project context: own personal + project + approved global.
	combinedCtx := access.WithSharedProjectRead(memory.WithReadScope(access.WithFixedScope(ctx, "bot-a", "proj-a"), memory.ScopeCombined, "bot-a", "proj-a"))
	combined, err := pw.Build(combinedCtx, prewarm.Request{Index: true})
	if err != nil {
		t.Fatalf("combined prewarm: %v", err)
	}
	for _, want := range []string{"PERSONAL PIN", "PROJECT PIN", "GLOBAL PIN"} {
		if !strings.Contains(combined.Text, want) {
			t.Fatalf("combined prewarm missing %s: %s", want, combined.Text)
		}
	}
	// Personal and project pins are present; title index lists complete IDs.
	if !strings.Contains(combined.Text, personal.Observation.ID) || !strings.Contains(combined.Text, project.Observation.ID) || !strings.Contains(combined.Text, global.Observation.ID) {
		t.Fatalf("combined prewarm missing complete IDs: %s", combined.Text)
	}

	// Cue matching: personal scope sees only personal cues; combined sees personal+project.
	cues := memory.NewCueService(memory.CueConfig{Store: db.Cues()})
	pm, err := cues.Match(personalCtx, memory.CueMatchInput{AgentID: "bot-a", Scope: memory.ScopePersonal, Command: "personal-cue", Now: time.Now().UTC()})
	if err != nil || len(pm) != 1 || pm[0].Observation.ID != personal.Observation.ID {
		t.Fatalf("personal cue match wrong: %+v err=%v", pm, err)
	}
	pmProject, err := cues.Match(personalCtx, memory.CueMatchInput{AgentID: "bot-a", Scope: memory.ScopePersonal, Command: "project-cue", Now: time.Now().UTC()})
	if err != nil || len(pmProject) != 0 {
		t.Fatalf("personal cue leaked project cue: %+v err=%v", pmProject, err)
	}
	combMatch, err := cues.Match(combinedCtx, memory.CueMatchInput{AgentID: "bot-a", Project: "proj-a", Scope: memory.ScopeCombined, Command: "project-cue", Now: time.Now().UTC()})
	if err != nil || len(combMatch) != 1 || combMatch[0].Observation.ID != project.Observation.ID {
		t.Fatalf("combined cue match project wrong: %+v err=%v", combMatch, err)
	}
	combPersonal, err := cues.Match(combinedCtx, memory.CueMatchInput{AgentID: "bot-a", Project: "proj-a", Scope: memory.ScopeCombined, Command: "personal-cue", Now: time.Now().UTC()})
	if err != nil || len(combPersonal) != 1 || combPersonal[0].Observation.ID != personal.Observation.ID {
		t.Fatalf("combined cue match personal wrong: %+v err=%v", combPersonal, err)
	}
}
