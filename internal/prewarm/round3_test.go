package prewarm_test

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/prewarm"
	"github.com/polyxmedia/mnemos/internal/storage"
)

type round3PrewarmEnv struct {
	db       *storage.DB
	svc      *memory.Service
	personal memory.SaveResult
	project  memory.SaveResult
	global   memory.SaveResult
	grant    *memory.GlobalGrant
	ctx      context.Context
	fixedCtx context.Context
}

func newRound3PrewarmEnv(t *testing.T) *round3PrewarmEnv {
	t.Helper()
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "round3-prewarm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	svc := memory.NewService(memory.Config{
		Store: db.Observations(),
		Verification: memory.VerificationConfig{
			Enabled: true, Reviewers: map[string][]string{"proj-a": {"reviewer"}, "proj-x": {"reviewer"}},
		},
		GlobalPublication: memory.GlobalPublicationConfig{
			Enabled: true, Approvers: map[string][]string{"proj-a": {"publisher"}, "proj-x": {"publisher"}},
		},
	})
	ctxA := access.WithFixedScope(ctx, "bot-a", "proj-a")
	ctxX := access.WithFixedScope(ctx, "bot-x", "proj-x")
	ctxAP := access.WithTrustedPersonalTask(ctx, "bot-a")
	ctxReviewX := access.WithFixedScope(ctx, "reviewer", "proj-x")
	ctxPublisherX := access.WithFixedScope(ctx, "publisher", "proj-x")
	personal, err := svc.Save(ctxAP, memory.SaveInput{
		Scope: memory.ScopePersonal, Title: "R3 PERSONAL PIN", Content: "r3 personal pin body", Type: memory.TypePattern,
		Pinned: true, Cues: []string{"cmd:r3-personal-cue"},
	})
	if err != nil {
		t.Fatal(err)
	}
	project, err := svc.Save(ctxA, memory.SaveInput{
		Scope: memory.ScopeProject, Project: "proj-a", Title: "R3 PROJECT PIN", Content: "r3 project pin body", Type: memory.TypeDecision,
		Pinned: true, Cues: []string{"cmd:r3-project-cue"}, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
	})
	if err != nil {
		t.Fatal(err)
	}
	global, err := svc.Save(ctxX, memory.SaveInput{
		Scope: memory.ScopeProject, Project: "proj-x", Title: "R3 GLOBAL PIN", Content: "r3 global pin body", Type: memory.TypeDecision,
		Pinned: true, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.VerifyObservation(ctxReviewX, memory.VerifyInput{
		ObservationID: global.Observation.ID, Project: "proj-x", ReviewerID: "reviewer",
		Decision: memory.VerificationApprove, Reason: "checked", EventKey: "r3-v-global", ExpectedRevision: 0,
	}); err != nil {
		t.Fatal(err)
	}
	grant, _, err := svc.ApplyGlobalPublication(ctxX, memory.GlobalPublicationInput{
		ObservationID: global.Observation.ID, Project: "proj-x", AudienceSubject: "bot-a",
		ApplicableProject: "proj-a", ValidUntil: time.Now().UTC().Add(time.Hour), EventKey: "r3-g-global",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.ApproveGlobalPublication(ctxPublisherX, memory.GlobalApprovalInput{GrantID: grant.ID, Basis: "reviewed", EventKey: "r3-a-global"}); err != nil {
		t.Fatal(err)
	}
	if err := memory.NewCueService(memory.CueConfig{Store: db.Cues()}).Add(ctxX, "bot-x", "proj-x", global.Observation.ID, []string{"cmd:r3-global-cue"}); err != nil {
		t.Fatal(err)
	}
	fixedCtx := access.WithSharedProjectRead(memory.WithReadScope(access.WithFixedScope(ctx, "bot-a", "proj-a"), memory.ScopeCombined, "bot-a", "proj-a"))
	return &round3PrewarmEnv{db: db, svc: svc, personal: *personal, project: *project, global: *global, grant: grant, ctx: ctx, fixedCtx: fixedCtx}
}

func TestCombinedPrewarmCuesStayAvailableWhenGlobalDisabledOrApproversCleared(t *testing.T) {
	env := newRound3PrewarmEnv(t)
	pw := prewarm.NewService(prewarm.Config{
		Observations: env.db.Observations(), Sessions: env.db.Sessions(), Skills: env.db.Skills(), Touches: env.db.Touches(),
	})
	svcOff := memory.NewService(memory.Config{
		Store: env.db.Observations(),
		Verification: memory.VerificationConfig{
			Enabled: true, Reviewers: map[string][]string{"proj-a": {"reviewer"}, "proj-x": {"reviewer"}},
		},
		GlobalPublication: memory.GlobalPublicationConfig{Enabled: false, Approvers: map[string][]string{"proj-a": {"publisher"}, "proj-x": {"publisher"}}},
		ScopeCapabilities: memory.ScopeCapabilities{Combined: true, GlobalPublication: true},
	})
	svcCleared := memory.NewService(memory.Config{
		Store: env.db.Observations(),
		Verification: memory.VerificationConfig{
			Enabled: true, Reviewers: map[string][]string{"proj-a": {"reviewer"}, "proj-x": {"reviewer"}},
		},
		GlobalPublication: memory.GlobalPublicationConfig{Enabled: true, Approvers: map[string][]string{}},
		ScopeCapabilities: memory.ScopeCapabilities{Combined: true, GlobalPublication: true},
	})
	cues := memory.NewCueService(memory.CueConfig{Store: env.db.Cues()})
	for name, svc := range map[string]*memory.Service{"disabled": svcOff, "approvers-cleared": svcCleared} {
		ctx := svc.ReadContext(env.fixedCtx)
		block, err := pw.Build(ctx, prewarm.Request{Index: true})
		if err != nil {
			t.Fatalf("%s combined prewarm: %v", name, err)
		}
		for _, want := range []string{"R3 PERSONAL PIN", "R3 PROJECT PIN"} {
			if !strings.Contains(block.Text, want) {
				t.Fatalf("%s combined prewarm lost %s: %s", name, want, block.Text)
			}
		}
		for _, forbidden := range []string{"R3 GLOBAL PIN", "r3 global pin body", env.global.Observation.ID} {
			if strings.Contains(block.Text, forbidden) {
				t.Fatalf("%s combined prewarm leaked %s: %s", name, forbidden, block.Text)
			}
		}
		for _, cue := range []string{"r3-personal-cue", "r3-project-cue"} {
			matched, err := cues.Match(ctx, memory.CueMatchInput{AgentID: "bot-a", Project: "proj-a", Scope: memory.ScopeCombined, Command: cue, Now: time.Now().UTC()})
			if err != nil || len(matched) != 1 {
				t.Fatalf("%s combined cue %s wrong: %+v err=%v", name, cue, matched, err)
			}
		}
		globCue, err := cues.Match(ctx, memory.CueMatchInput{AgentID: "bot-a", Project: "proj-a", Scope: memory.ScopeCombined, Command: "r3-global-cue", Now: time.Now().UTC()})
		if err != nil {
			t.Fatalf("%s global cue error: %v", name, err)
		}
		if len(globCue) != 0 {
			t.Fatalf("%s global cue leaked: %+v", name, globCue)
		}
	}
	// Re-enable: the still-approved grant projects again.
	block, err := pw.Build(env.svc.ReadContext(env.fixedCtx), prewarm.Request{Index: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(block.Text, "R3 GLOBAL PIN") || !strings.Contains(block.Text, env.global.Observation.ID) {
		t.Fatalf("re-enabled combined prewarm missing global: %s", block.Text)
	}
}

type revokePrewarmReader struct {
	memory.Reader
	titleIndex interface {
		ListTitleIndex(context.Context, string, string, int) ([]memory.Observation, error)
	}
	recheck interface {
		RecheckReadVisible(ctx context.Context, id string, scope memory.Scope, agentID, project string, includeRaw, includeStale bool, at time.Time) (bool, error)
	}
	svc       *memory.Service
	grantID   string
	targetID  string
	once      sync.Once
	triggered bool
}

func (r *revokePrewarmReader) revokeIfTarget(rows []memory.Observation) {
	for _, o := range rows {
		if o.ID == r.targetID {
			r.triggered = true
			r.once.Do(func() {
				_, _, _ = r.svc.RevokeGlobalPublication(access.WithFixedScope(context.Background(), "bot-x", "proj-x"), memory.GlobalApprovalInput{GrantID: r.grantID, Basis: "concurrent revoke", EventKey: "r3-revoke-during-prewarm"})
			})
			return
		}
	}
}

func (r *revokePrewarmReader) ListPinned(ctx context.Context, agentID, project string, limit int) ([]memory.Observation, error) {
	rows, err := r.Reader.ListPinned(ctx, agentID, project, limit)
	if err == nil {
		r.revokeIfTarget(rows)
	}
	return rows, err
}

func (r *revokePrewarmReader) ListTitleIndex(ctx context.Context, agentID, project string, limit int) ([]memory.Observation, error) {
	rows, err := r.titleIndex.ListTitleIndex(ctx, agentID, project, limit)
	if err == nil {
		r.revokeIfTarget(rows)
	}
	return rows, err
}

func (r *revokePrewarmReader) RecheckReadVisible(ctx context.Context, id string, scope memory.Scope, agentID, project string, includeRaw, includeStale bool, at time.Time) (bool, error) {
	return r.recheck.RecheckReadVisible(ctx, id, scope, agentID, project, includeRaw, includeStale, at)
}

func TestPrewarmPreReturnConcurrentRevocationRecheck(t *testing.T) {
	env := newRound3PrewarmEnv(t)
	base := env.db.Observations()
	wrapped := &revokePrewarmReader{
		Reader: base,
		titleIndex: base.(interface {
			ListTitleIndex(context.Context, string, string, int) ([]memory.Observation, error)
		}),
		recheck: base.(interface {
			RecheckReadVisible(ctx context.Context, id string, scope memory.Scope, agentID, project string, includeRaw, includeStale bool, at time.Time) (bool, error)
		}),
		svc:      env.svc,
		grantID:  env.grant.ID,
		targetID: env.global.Observation.ID,
	}
	pw := prewarm.NewService(prewarm.Config{
		Observations: wrapped, Sessions: env.db.Sessions(), Skills: env.db.Skills(), Touches: env.db.Touches(),
	})
	block, err := pw.Build(env.svc.ReadContext(env.fixedCtx), prewarm.Request{Index: true})
	if err != nil {
		t.Fatal(err)
	}
	if !wrapped.triggered {
		t.Fatal("prewarm revocation hook did not fire")
	}
	if strings.Contains(block.Text, "R3 GLOBAL PIN") || strings.Contains(block.Text, "r3 global pin body") || strings.Contains(block.Text, env.global.Observation.ID) {
		t.Fatalf("concurrently revoked global leaked through prewarm: %s", block.Text)
	}
	if !strings.Contains(block.Text, "R3 PERSONAL PIN") || !strings.Contains(block.Text, "R3 PROJECT PIN") {
		t.Fatalf("prewarm recheck dropped personal/project: %s", block.Text)
	}
}
