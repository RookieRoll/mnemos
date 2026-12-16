package skills_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/skills"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func TestBoundSkillWriteCannotSpoofProject(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "skills-write.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc := skills.NewService(skills.Config{Store: db.Skills()})
	effective, err := access.Resolve(access.Policy{Identity: access.Identity{HostID: "h", SubjectID: "agent", ProjectID: "app", WorkspaceID: "w", HostInstance: "i", SessionID: "s"}, Mode: access.ReadWrite, WriterID: "agent", Recall: true, Capture: true}, access.RequestScope{})
	if err != nil {
		t.Fatal(err)
	}
	bound := access.WithEffective(ctx, effective)
	if _, err := svc.Save(bound, skills.SaveInput{Name: "forged", Description: "migration", Procedure: "steps", Tags: []string{"project:other"}}); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("forged project skill save error=%v", err)
	}
	sk, err := svc.Save(bound, skills.SaveInput{Name: "owned", Description: "synthetic migration", Procedure: "steps"})
	if err != nil {
		t.Fatal(err)
	}
	if len(sk.Tags) != 1 || sk.Tags[0] != "project:app" {
		t.Fatalf("bound skill tags=%v", sk.Tags)
	}
	rows, err := svc.List(bound, "")
	if err != nil || len(rows) != 1 || rows[0].Name != "owned" {
		t.Fatalf("bound skill list=%+v err=%v", rows, err)
	}
}

func TestBoundSkillRecallAndWriteAreProjectScoped(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "skills.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc := skills.NewService(skills.Config{Store: db.Skills()})
	for _, project := range []string{"app", "other"} {
		if _, err := svc.Save(ctx, skills.SaveInput{AgentID: "default", Name: "synthetic " + project, Description: "migration procedure", Procedure: "synthetic migration steps", Tags: []string{"project:" + project}}); err != nil {
			t.Fatal(err)
		}
	}
	effective, err := access.Resolve(access.Policy{Identity: access.Identity{HostID: "h", SubjectID: "default", ProjectID: "app", WorkspaceID: "w", HostInstance: "i", SessionID: "s"}, Mode: access.ReadOnly, Recall: true}, access.RequestScope{})
	if err != nil {
		t.Fatal(err)
	}
	bound := access.WithEffective(ctx, effective)
	matches, err := svc.Match(bound, skills.MatchInput{Query: "migration"})
	if err != nil || len(matches) != 1 || matches[0].Skill.Tags[0] != "project:app" {
		t.Fatalf("in-scope skill matches=%+v err=%v", matches, err)
	}
	if _, err := svc.Save(bound, skills.SaveInput{Name: "forbidden", Description: "blocked", Procedure: "blocked"}); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("read-only skill save err=%v", err)
	}
}
