package mcp

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func TestPersonalScopeRequiresTrustedSubjectAndExplicitNoProjectTask(t *testing.T) {
	srv := NewServer(Config{Name: "mnemos"})
	base := context.Background()
	bound := access.WithEffective(base, access.Effective{
		Identity: access.Identity{HostID: "h", SubjectID: "bot-a", ProjectID: "proj-a", WorkspaceID: "w", HostInstance: "i", SessionID: "s"},
		Recall:   true, Inject: true, Capture: true, Touch: true, Write: true,
	})
	fixedBound := access.WithFixedScope(base, "bot-a", "proj-a")
	fixedAgent := NewServer(Config{Name: "mnemos", FixedAgentID: "bot-a"})

	// Negative: project-bound identity/fixed scope, missing binding, and
	// FixedAgentID alone cannot prove no-project. Omitted fields and caller
	// scope values are never treated as that confirmation.
	for name, tc := range map[string]struct {
		srv *Server
		ctx context.Context
	}{
		"managed project-bound": {srv, bound},
		"fixed project-bound":   {srv, fixedBound},
		"missing binding":       {srv, base},
		"fixed agent alone":     {fixedAgent, base},
		"trusted subject only":  {srv, access.WithTrustedSubject(base, "bot-a")},
		"personal marker only":  {srv, access.WithPersonalScope(base, "bot-a")},
	} {
		if _, _, err := tc.srv.prepareWriteScope(tc.ctx, memory.ScopePersonal, "", "", ""); err == nil {
			t.Fatalf("%s opened personal write scope", name)
		}
		if _, _, _, _, err := tc.srv.prepareReadScope(tc.ctx, memory.ScopePersonal, "", ""); err == nil {
			t.Fatalf("%s opened personal read scope", name)
		}
	}

	// Unknown or malformed task state fails closed even when a trusted subject
	// is present.
	unknownTask := access.WithTrustedTask(access.WithTrustedSubject(base, "bot-a"), access.TrustedTask{SubjectID: "bot-a"})
	boundNoProject := access.WithTrustedTask(access.WithTrustedSubject(base, "bot-a"), access.TrustedTask{SubjectID: "bot-a", Project: access.TaskProjectExplicitBound})
	noneWithProject := access.WithTrustedTask(access.WithTrustedSubject(base, "bot-a"), access.TrustedTask{SubjectID: "bot-a", ProjectID: "proj-a", Project: access.TaskProjectExplicitNone})
	wrongSubject := access.WithTrustedTask(access.WithTrustedSubject(base, "bot-a"), access.TrustedTask{SubjectID: "bot-b", Project: access.TaskProjectExplicitNone})
	taskOnly := access.WithTrustedTask(base, access.TrustedTask{SubjectID: "bot-a", Project: access.TaskProjectExplicitNone})
	for name, ctx := range map[string]context.Context{
		"unknown task state":        unknownTask,
		"bound without project":     boundNoProject,
		"no-project with project":   noneWithProject,
		"task subject mismatch":     wrongSubject,
		"task without trusted subj": taskOnly,
	} {
		if _, _, err := srv.prepareWriteScope(ctx, memory.ScopePersonal, "", "", ""); err == nil {
			t.Fatalf("%s opened personal write scope", name)
		}
		if _, _, _, _, err := srv.prepareReadScope(ctx, memory.ScopePersonal, "", ""); err == nil {
			t.Fatalf("%s opened personal read scope", name)
		}
	}
	// Unknown state is rejected for project/combined operations too.
	if _, _, _, _, err := srv.prepareReadScope(unknownTask, memory.ScopeCombined, "", "proj-a"); err == nil {
		t.Fatal("unknown task state opened combined read")
	}

	// Positive: explicit per-task no-project state plus a trusted subject opens
	// the usable no-project personal path and binds both markers.
	noProject := access.WithTrustedNoProjectTask(base, "bot-a")
	ctx, project, err := srv.prepareWriteScope(noProject, memory.ScopePersonal, "", "", "")
	if err != nil || project != "" {
		t.Fatalf("explicit trusted no-project personal write rejected: project=%q err=%v", project, err)
	}
	if subject, ok := access.PersonalScopeFromContext(ctx); !ok || subject != "bot-a" {
		t.Fatalf("trusted no-project subject not bound: %q %v", subject, ok)
	}
	if subject, ok := access.TrustedSubjectFromContext(ctx); !ok || subject != "bot-a" {
		t.Fatalf("server-side trusted subject not bound: %q %v", subject, ok)
	}
	rctx, scope, subject, rproject, err := srv.prepareReadScope(noProject, memory.ScopePersonal, "", "")
	if err != nil || scope != memory.ScopePersonal || subject != "bot-a" || rproject != "" {
		t.Fatalf("explicit trusted no-project personal read wrong: scope=%q subject=%q project=%q err=%v", scope, subject, rproject, err)
	}
	if got, ok := access.PersonalScopeFromContext(rctx); !ok || got != "bot-a" {
		t.Fatalf("personal read domain subject not bound: %q %v", got, ok)
	}

	// Combined with project keeps the in-project retrieval of the caller's own
	// personal rows for project-bound and fixed subjects; omitting the project
	// requires explicit no-project task state.
	if _, _, _, _, err := srv.prepareReadScope(bound, memory.ScopeCombined, "", ""); err == nil {
		t.Fatal("project-bound managed identity omitted project for combined read")
	}
	if _, _, _, _, err := srv.prepareReadScope(bound, memory.ScopeGlobal, "", ""); err == nil {
		t.Fatal("project-bound managed identity omitted project for global read")
	}
	ctxCombined, scope, subject, rproject, err := srv.prepareReadScope(bound, memory.ScopeCombined, "", "proj-a")
	if err != nil || scope != memory.ScopeCombined || subject != "bot-a" || rproject != "proj-a" {
		t.Fatalf("in-project combined read wrong: scope=%q subject=%q project=%q err=%v", scope, subject, rproject, err)
	}
	if _, ok := access.PersonalScopeFromContext(ctxCombined); ok {
		t.Fatal("combined in-project read must not set direct personal domain marker")
	}
	if _, _, _, _, err := srv.prepareReadScope(fixedBound, memory.ScopeCombined, "", ""); err == nil {
		t.Fatal("fixed scope omitted project for combined read")
	}
	if _, _, _, _, err := srv.prepareReadScope(noProject, memory.ScopeCombined, "", ""); err != nil {
		t.Fatalf("explicit no-project combined read rejected: %v", err)
	}
	if _, _, _, _, err := srv.prepareReadScope(noProject, memory.ScopeCombined, "", "proj-a"); err == nil {
		t.Fatal("no-project task state opened project-bound combined read")
	}
	// Fixed HTTP subject can use combined with an explicit project, but cannot
	// open direct personal without an explicit no-project task marker.
	if _, _, _, _, err := fixedAgent.prepareReadScope(base, memory.ScopeCombined, "", "proj-a"); err != nil {
		t.Fatalf("fixed in-project combined read rejected: %v", err)
	}
	if _, _, _, _, err := fixedAgent.prepareReadScope(base, memory.ScopeCombined, "", ""); err == nil {
		t.Fatal("fixed agent omitted project for combined read without task state")
	}
}

func TestExplicitNoProjectPersonalMCPHandlerPath(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "explicit-personal.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	mem := memory.NewService(memory.Config{Store: db.Observations()})
	srv := NewServer(Config{Name: "mnemos", Memory: mem})

	explicit := access.WithTrustedNoProjectTask(ctx, "bot-a")
	res, _, err := srv.handleSave(explicit, nil, saveArgs{
		Title: "explicit personal", Content: "explicit personal body", Type: "pattern", Scope: "personal",
	})
	if err != nil || res == nil || res.IsError {
		t.Fatalf("explicit no-project personal MCP save failed: res=%v err=%v", res, err)
	}
	var personalRows, sharedRows int
	if err := db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM personal_observations WHERE title='explicit personal'`).Scan(&personalRows); err != nil || personalRows != 1 {
		t.Fatalf("explicit personal row=%d err=%v", personalRows, err)
	}
	if err := db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM observations`).Scan(&sharedRows); err != nil || sharedRows != 0 {
		t.Fatalf("explicit personal wrote shared observations=%d err=%v", sharedRows, err)
	}
	if res, _, err := srv.handleSessionStart(explicit, nil, sessionStartArgs{Scope: "personal", Goal: "explicit no-project work"}); err != nil || res == nil || res.IsError {
		t.Fatalf("explicit no-project personal session start failed: res=%v err=%v", res, err)
	}
	// The same handler without explicit per-task no-project state fails closed.
	if _, _, err := srv.handleSave(access.WithTrustedSubject(ctx, "bot-a"), nil, saveArgs{
		Title: "missing task state", Content: "must not save", Type: "pattern", Scope: "personal",
	}); err == nil {
		t.Fatal("personal MCP save without explicit no-project task state succeeded")
	}
}
