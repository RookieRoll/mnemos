package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/storage"
)

type round3GlobalEnv struct {
	db       *storage.DB
	mem      *memory.Service
	srv      *Server
	sourceID string
}

func newRound3GlobalEnv(t *testing.T) *round3GlobalEnv {
	t.Helper()
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "global-apply-round3.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	mem := memory.NewService(memory.Config{
		Store: db.Observations(),
		Verification: memory.VerificationConfig{
			Enabled: true, Reviewers: map[string][]string{"proj-a": {"reviewer"}},
		},
		GlobalPublication: memory.GlobalPublicationConfig{
			Enabled: true, Approvers: map[string][]string{"proj-a": {"reviewer", "publisher"}, "proj-b": {"reviewer"}},
		},
	})
	author := access.WithFixedScope(ctx, "bot-a", "proj-a")
	source, err := mem.Save(author, memory.SaveInput{
		Scope: memory.ScopeProject, Project: "proj-a", Title: "formal source", Content: "formal source secret body",
		Type: memory.TypeDecision, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
	})
	if err != nil {
		t.Fatal(err)
	}
	reviewer := access.WithFixedScope(ctx, "reviewer", "proj-a")
	if _, err := mem.VerifyObservation(reviewer, memory.VerifyInput{
		ObservationID: source.Observation.ID, Project: "proj-a", ReviewerID: "reviewer",
		Decision: memory.VerificationApprove, Reason: "checked", EventKey: "round3-verify", ExpectedRevision: 0,
	}); err != nil {
		t.Fatal(err)
	}
	return &round3GlobalEnv{
		db: db, mem: mem, srv: NewServer(Config{Name: "mnemos", Memory: mem}), sourceID: source.Observation.ID,
	}
}

func round3BoundCtx(ctx context.Context, subject, project string, capture, write bool) context.Context {
	return access.WithEffective(ctx, access.Effective{
		Identity: access.Identity{HostID: "h", SubjectID: subject, ProjectID: project, WorkspaceID: "w", HostInstance: "i", SessionID: "round3-session"},
		Recall:   true, Inject: true, Capture: capture, Write: write,
	})
}

func round3ResultMap(t *testing.T, res *mcpsdk.CallToolResult) map[string]any {
	t.Helper()
	if res == nil || len(res.Content) == 0 {
		t.Fatal("missing tool result content")
	}
	text, ok := res.Content[0].(*mcpsdk.TextContent)
	if !ok {
		t.Fatalf("unexpected content type %T", res.Content[0])
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(text.Text), &out); err != nil {
		t.Fatalf("decode tool result: %v (%s)", err, text.Text)
	}
	return out
}

func TestGlobalPublicationThreeWritesInheritPermissionsAndRejectSessionID(t *testing.T) {
	env := newRound3GlobalEnv(t)
	ctx := context.Background()
	app := "proj-a"
	until := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	rejectedCtxs := []struct {
		name string
		ctx  context.Context
		proj string
	}{
		{"managed read-only", round3BoundCtx(ctx, "bot-a", "proj-a", true, false), "proj-a"},
		{"managed write disabled", round3BoundCtx(ctx, "bot-a", "proj-a", false, false), "proj-a"},
		{"managed cross project", round3BoundCtx(ctx, "bot-a", "proj-a", true, true), "proj-b"},
	}
	for _, tc := range rejectedCtxs {
		for _, tool := range []string{"save", "correct", "convention"} {
			key := "reject-" + strings.ReplaceAll(tc.name, " ", "-") + "-" + tool
			switch tool {
			case "save":
				_, _, err := env.srv.handleSave(tc.ctx, nil, saveArgs{
					Title: "x", Content: "must not create", Type: "pattern", Scope: "global", Project: tc.proj,
					ObservationID: env.sourceID, AudienceSubject: "aud", ApplicableProject: &app, ValidUntil: until, EventKey: key,
				})
				if err == nil {
					t.Fatalf("%s save global apply succeeded", tc.name)
				}
			case "correct":
				_, _, err := env.srv.handleCorrect(tc.ctx, nil, correctArgs{
					Title: "x", Tried: "a", WrongBecause: "b", Fix: "c", Scope: "global", Project: tc.proj,
					ObservationID: env.sourceID, AudienceSubject: "aud", ApplicableProject: &app, ValidUntil: until, EventKey: key,
				})
				if err == nil {
					t.Fatalf("%s correct global apply succeeded", tc.name)
				}
			case "convention":
				_, _, err := env.srv.handleConvention(tc.ctx, nil, conventionArgs{
					Title: "x", Rule: "r", Scope: "global", Project: tc.proj,
					ObservationID: env.sourceID, AudienceSubject: "aud", ApplicableProject: &app, ValidUntil: until, EventKey: key,
				})
				if err == nil {
					t.Fatalf("%s convention global apply succeeded", tc.name)
				}
			}
		}
	}
	// session_id is not applicable to publication applications on all three writes.
	fixed := access.WithFixedScope(ctx, "bot-a", "proj-a")
	for _, tool := range []string{"save", "correct", "convention"} {
		key := "session-reject-" + tool
		switch tool {
		case "save":
			_, _, err := env.srv.handleSave(fixed, nil, saveArgs{
				Title: "x", Content: "must not create", Type: "pattern", Scope: "global", Project: "proj-a",
				ObservationID: env.sourceID, AudienceSubject: "aud", ApplicableProject: &app, ValidUntil: until, EventKey: key, SessionID: "not-applicable",
			})
			if err == nil || !strings.Contains(err.Error(), "session_id") {
				t.Fatalf("save global apply session_id err=%v", err)
			}
		case "correct":
			_, _, err := env.srv.handleCorrect(fixed, nil, correctArgs{
				Title: "x", Tried: "a", WrongBecause: "b", Fix: "c", Scope: "global", Project: "proj-a",
				ObservationID: env.sourceID, AudienceSubject: "aud", ApplicableProject: &app, ValidUntil: until, EventKey: key, SessionID: "not-applicable",
			})
			if err == nil || !strings.Contains(err.Error(), "session_id") {
				t.Fatalf("correct global apply session_id err=%v", err)
			}
		case "convention":
			_, _, err := env.srv.handleConvention(fixed, nil, conventionArgs{
				Title: "x", Rule: "r", Scope: "global", Project: "proj-a",
				ObservationID: env.sourceID, AudienceSubject: "aud", ApplicableProject: &app, ValidUntil: until, EventKey: key, SessionID: "not-applicable",
			})
			if err == nil || !strings.Contains(err.Error(), "session_id") {
				t.Fatalf("convention global apply session_id err=%v", err)
			}
		}
	}
	var grants, obs int
	if err := env.db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM observation_global_grants`).Scan(&grants); err != nil {
		t.Fatal(err)
	}
	if err := env.db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM observations`).Scan(&obs); err != nil {
		t.Fatal(err)
	}
	if grants != 0 || obs != 1 {
		t.Fatalf("rejected global applies wrote rows: grants=%d observations=%d", grants, obs)
	}
	stats := env.mem.WriteStats()
	if stats.PublicationRequests != 12 || stats.PublicationRejected != 12 || stats.PublicationSubmitted != 0 || stats.PublicationReplayed != 0 || stats.PublicationUnknown != 0 {
		t.Fatalf("publication rejection stats wrong: %+v", stats)
	}
}

func TestGlobalPublicationApplyReasonPersistenceStatsAndConflict(t *testing.T) {
	env := newRound3GlobalEnv(t)
	ctx := context.Background()
	writer := round3BoundCtx(ctx, "bot-a", "proj-a", true, true)
	app := "proj-a"
	until := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	saveIn := func(key, reason, sessionID string) saveArgs {
		return saveArgs{
			Title: "publish via save", Content: "must not create observation", Type: "pattern", Scope: "global",
			Project: "proj-a", ObservationID: env.sourceID, AudienceSubject: "aud-save",
			ApplicableProject: &app, ValidUntil: until, EventKey: key, Rationale: reason, SessionID: sessionID,
		}
	}
	// Invalid inapplicable session_id counts as a rejected application request.
	if _, _, err := env.srv.handleSave(writer, nil, saveIn("bad-session", "bad reason", "session-x")); err == nil {
		t.Fatal("global apply with session_id succeeded")
	}
	stats := env.mem.WriteStats()
	if stats.PublicationRequests != 1 || stats.PublicationRejected != 1 || stats.PublicationSubmitted != 0 {
		t.Fatalf("preflight publication stats wrong: %+v", stats)
	}
	// New application persists its reason as application_basis and includes it in the response.
	res, _, err := env.srv.handleSave(writer, nil, saveIn("apply-save", "audit reason one", ""))
	if err != nil || res == nil || res.IsError {
		t.Fatalf("save global apply failed: res=%v err=%v", res, err)
	}
	receipt := round3ResultMap(t, res)
	if receipt["result"] != "applied" || receipt["application_basis"] != "audit reason one" || receipt["status"] != "pending" {
		t.Fatalf("save global apply receipt wrong: %v", receipt)
	}
	grantID, _ := receipt["grant_id"].(string)
	if grantID == "" {
		t.Fatalf("missing grant id: %v", receipt)
	}
	// Same key/payload replays; same key with edited reason conflicts.
	res, _, err = env.srv.handleSave(writer, nil, saveIn("apply-save", "audit reason one", ""))
	if err != nil || res == nil || res.IsError {
		t.Fatalf("save global apply replay failed: res=%v err=%v", res, err)
	}
	replayed := round3ResultMap(t, res)
	if replayed["result"] != "replayed" || replayed["replayed"] != true || replayed["grant_id"] != grantID {
		t.Fatalf("save global apply replay receipt wrong: %v", replayed)
	}
	res, _, err = env.srv.handleSave(writer, nil, saveIn("apply-save", "edited reason", ""))
	if err != nil || res == nil || !res.IsError {
		t.Fatalf("save global apply reason edit did not conflict: res=%v err=%v", res, err)
	}
	var basis string
	if err := env.db.SQL().QueryRowContext(ctx, `SELECT application_basis FROM observation_global_grants WHERE id=?`, grantID).Scan(&basis); err != nil || basis != "audit reason one" {
		t.Fatalf("persisted application basis=%q err=%v", basis, err)
	}
	stats = env.mem.WriteStats()
	if stats.PublicationRequests != 4 || stats.PublicationSubmitted != 1 || stats.PublicationReplayed != 1 || stats.PublicationRejected != 2 || stats.PublicationUnknown != 0 {
		t.Fatalf("publication stats after save sequence wrong: %+v", stats)
	}
	// Correct and convention use their reason fields and persist them too.
	corrRes, _, err := env.srv.handleCorrect(writer, nil, correctArgs{
		Title: "corr", Tried: "a", WrongBecause: "b", Fix: "c", TriggerContext: "correct audit reason",
		Scope: "global", Project: "proj-a", ObservationID: env.sourceID, AudienceSubject: "aud-correct",
		ApplicableProject: &app, ValidUntil: until, EventKey: "apply-correct",
	})
	if err != nil || corrRes == nil || corrRes.IsError {
		t.Fatalf("correct global apply failed: res=%v err=%v", corrRes, err)
	}
	corrReceipt := round3ResultMap(t, corrRes)
	if corrReceipt["application_basis"] != "correct audit reason" {
		t.Fatalf("correct application basis wrong: %v", corrReceipt)
	}
	convRes, _, err := env.srv.handleConvention(writer, nil, conventionArgs{
		Title: "conv", Rule: "rule", Rationale: "convention audit reason",
		Scope: "global", Project: "proj-a", ObservationID: env.sourceID, AudienceSubject: "aud-convention",
		ApplicableProject: &app, ValidUntil: until, EventKey: "apply-convention",
	})
	if err != nil || convRes == nil || convRes.IsError {
		t.Fatalf("convention global apply failed: res=%v err=%v", convRes, err)
	}
	convReceipt := round3ResultMap(t, convRes)
	if convReceipt["application_basis"] != "convention audit reason" {
		t.Fatalf("convention application basis wrong: %v", convReceipt)
	}
	stats = env.mem.WriteStats()
	if stats.PublicationRequests != 6 || stats.PublicationSubmitted != 3 || stats.PublicationReplayed != 1 || stats.PublicationRejected != 2 {
		t.Fatalf("publication stats after all writes wrong: %+v", stats)
	}
	raw, _ := json.Marshal(stats)
	for _, secret := range []string{"formal source secret body", "audit reason one", "correct audit reason", "convention audit reason", "apply-save"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("publication stats leaked %q: %s", secret, raw)
		}
	}
}

type unknownApplyStore struct {
	memory.Store
	gps      memory.GlobalPublicationStore
	untrack  memory.UntrackedGetter
	failOnce bool
}

func (s *unknownApplyStore) GetUntracked(ctx context.Context, id string) (*memory.Observation, error) {
	return s.untrack.GetUntracked(ctx, id)
}
func (s *unknownApplyStore) ApplyGlobalPublication(ctx context.Context, grant memory.GlobalGrant) (*memory.GlobalGrant, bool, error) {
	if s.failOnce {
		s.failOnce = false
		return nil, false, memory.ErrCommitOutcomeUnknown
	}
	return s.gps.ApplyGlobalPublication(ctx, grant)
}
func (s *unknownApplyStore) GetGlobalGrant(ctx context.Context, id string) (*memory.GlobalGrant, error) {
	return s.gps.GetGlobalGrant(ctx, id)
}
func (s *unknownApplyStore) ApproveGlobalPublication(ctx context.Context, id, approver, basis, eventKey, payloadHash string, at time.Time) (*memory.GlobalGrant, bool, error) {
	return s.gps.ApproveGlobalPublication(ctx, id, approver, basis, eventKey, payloadHash, at)
}
func (s *unknownApplyStore) RevokeGlobalPublication(ctx context.Context, id, actor, basis, eventKey, payloadHash string, at time.Time) (*memory.GlobalGrant, bool, error) {
	return s.gps.RevokeGlobalPublication(ctx, id, actor, basis, eventKey, payloadHash, at)
}
func (s *unknownApplyStore) ListGlobalGrants(ctx context.Context) ([]memory.GlobalGrant, error) {
	return s.gps.ListGlobalGrants(ctx)
}

func TestGlobalPublicationApplyUnknownOutcomeCountsSeparately(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "publication-unknown.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	seed := memory.NewService(memory.Config{
		Store:             db.Observations(),
		Verification:      memory.VerificationConfig{Enabled: true, Reviewers: map[string][]string{"proj-a": {"reviewer"}}},
		GlobalPublication: memory.GlobalPublicationConfig{Enabled: true, Approvers: map[string][]string{"proj-a": {"reviewer"}}},
	})
	author := access.WithFixedScope(ctx, "bot-a", "proj-a")
	source, err := seed.Save(author, memory.SaveInput{
		Scope: memory.ScopeProject, Project: "proj-a", Title: "unknown source", Content: "unknown source body",
		Type: memory.TypeDecision, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
	})
	if err != nil {
		t.Fatal(err)
	}
	reviewer := access.WithFixedScope(ctx, "reviewer", "proj-a")
	if _, err := seed.VerifyObservation(reviewer, memory.VerifyInput{
		ObservationID: source.Observation.ID, Project: "proj-a", ReviewerID: "reviewer",
		Decision: memory.VerificationApprove, Reason: "checked", EventKey: "unknown-verify", ExpectedRevision: 0,
	}); err != nil {
		t.Fatal(err)
	}
	base := db.Observations()
	store := &unknownApplyStore{
		Store: base, gps: base.(memory.GlobalPublicationStore), untrack: base.(memory.UntrackedGetter), failOnce: true,
	}
	svc := memory.NewService(memory.Config{
		Store: store,
		Verification: memory.VerificationConfig{
			Enabled: true, Reviewers: map[string][]string{"proj-a": {"reviewer"}},
		},
		GlobalPublication: memory.GlobalPublicationConfig{Enabled: true, Approvers: map[string][]string{"proj-a": {"reviewer"}}},
	})
	in := memory.GlobalPublicationInput{
		ObservationID: source.Observation.ID, Project: "proj-a", AudienceSubject: "aud-unknown",
		ApplicableProject: "proj-a", ValidUntil: time.Now().UTC().Add(time.Hour), EventKey: "unknown-apply", Reason: "unknown test",
	}
	if _, _, err := svc.ApplyGlobalPublication(author, in); !errors.Is(err, memory.ErrCommitOutcomeUnknown) {
		t.Fatalf("unknown apply error=%v", err)
	}
	stats := svc.WriteStats()
	if stats.PublicationRequests != 1 || stats.PublicationUnknown != 1 || stats.PublicationRejected != 0 ||
		stats.PublicationSubmitted != 0 || stats.PublicationReplayed != 0 {
		t.Fatalf("unknown publication stats wrong: %+v", stats)
	}
	if _, _, err := svc.ApplyGlobalPublication(author, in); err != nil {
		t.Fatalf("retry after unknown: %v", err)
	}
	stats = svc.WriteStats()
	if stats.PublicationRequests != 2 || stats.PublicationUnknown != 1 || stats.PublicationSubmitted != 1 {
		t.Fatalf("post-retry publication stats wrong: %+v", stats)
	}
}
