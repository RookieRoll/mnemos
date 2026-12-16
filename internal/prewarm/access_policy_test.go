package prewarm

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func TestBuildHonorsRecallAndInjectionAsSeparateCapabilities(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "prewarm-policy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	service := NewService(Config{Observations: db.Observations(), Sessions: db.Sessions(), Skills: db.Skills(), Touches: db.Touches()})
	identity := access.Identity{HostID: "host", SubjectID: "agent", ProjectID: "project", WorkspaceID: "workspace", HostInstance: "instance", SessionID: "session"}
	base := access.Policy{Identity: identity, Mode: access.ReadWrite, WriterID: "agent", Recall: true, Inject: true}
	noInjection := base
	noInjection.Inject = false
	ctxNoInjection := access.WithEffective(ctx, mustResolve(t, noInjection))
	if _, err := service.Build(ctxNoInjection, Request{Mode: ModeSessionStart, AgentID: "agent", Project: "project"}); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("disabled injection error=%v", err)
	}
	noRecall := base
	noRecall.Recall = false
	ctxNoRecall := access.WithEffective(ctx, mustResolve(t, noRecall))
	block, err := service.Build(ctxNoRecall, Request{Mode: ModeSessionStart, AgentID: "agent", Project: "project"})
	if err != nil || block == nil || block.Text != "" {
		t.Fatalf("disabled recall block=%+v err=%v", block, err)
	}
}

func mustResolve(t *testing.T, policy access.Policy) access.Effective {
	t.Helper()
	effective, err := access.Resolve(policy, access.RequestScope{})
	if err != nil {
		t.Fatal(err)
	}
	return effective
}
