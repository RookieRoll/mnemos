package prewarm_test

import (
	"context"
	"strings"
	"testing"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/prewarm"
	"github.com/polyxmedia/mnemos/internal/session"
)

func TestBoundPrewarmOmitsOtherSessionHistory(t *testing.T) {
	pw, _, sess, _, _ := newFixture(t)
	ctx := context.Background()
	failed, err := sess.Open(ctx, session.OpenInput{AgentID: "agent", Project: "P", Goal: "private-failed-goal"})
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Close(ctx, session.CloseInput{ID: failed.ID, Summary: "private-failed-summary", Status: session.StatusFailed}); err != nil {
		t.Fatal(err)
	}
	current, err := sess.Open(ctx, session.OpenInput{AgentID: "agent", Project: "P", Goal: "current-goal"})
	if err != nil {
		t.Fatal(err)
	}
	effective, err := access.Resolve(access.Policy{
		Identity: access.Identity{HostID: "host", SubjectID: "agent", ProjectID: "P", WorkspaceID: "workspace", HostInstance: "instance", SessionID: current.ID},
		Mode:     access.ReadWrite, WriterID: "agent", Recall: true, Inject: true,
	}, access.RequestScope{})
	if err != nil {
		t.Fatal(err)
	}
	bound := access.WithEffective(ctx, effective)
	block, err := pw.Build(bound, prewarm.Request{Mode: prewarm.ModeSessionStart, SessionID: current.ID})
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"private-failed-goal", "private-failed-summary"} {
		if strings.Contains(block.Text, value) {
			t.Errorf("bound session-start prewarm leaked %q: %s", value, block.Text)
		}
	}
	legacy, err := pw.Build(ctx, prewarm.Request{Mode: prewarm.ModeSessionStart, Project: "P"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(legacy.Text, "private-failed-goal") || !strings.Contains(legacy.Text, "private-failed-summary") {
		t.Fatalf("unmanaged legacy recent sessions changed: %s", legacy.Text)
	}
	premortem, err := pw.Build(bound, prewarm.Request{Mode: prewarm.ModePremortem, Project: "P", Goal: "private-failed-goal"})
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"private-failed-goal", "private-failed-summary"} {
		if strings.Contains(premortem.Text, value) {
			t.Errorf("bound premortem prewarm leaked %q: %s", value, premortem.Text)
		}
	}
	legacyPremortem, err := pw.Build(ctx, prewarm.Request{Mode: prewarm.ModePremortem, Project: "P", Goal: "private-failed-goal"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(legacyPremortem.Text, "private-failed-goal") || !strings.Contains(legacyPremortem.Text, "private-failed-summary") {
		t.Fatalf("unmanaged legacy premortem changed: %s", legacyPremortem.Text)
	}
}
