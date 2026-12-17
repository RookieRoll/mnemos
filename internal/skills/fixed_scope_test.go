package skills_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/skills"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func newFixedSkillService(t *testing.T) (*skills.Service, *storage.DB) {
	t.Helper()
	db, err := storage.Open(context.Background(), filepath.Join(t.TempDir(), "skills-fixed.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return skills.NewService(skills.Config{Store: db.Skills()}), db
}

func hasProjectTag(tags []string, want string) bool {
	for _, tag := range tags {
		if tag == want {
			return true
		}
	}
	return false
}

func TestFixedScopeSkillMatchFiltersBeforeLimit(t *testing.T) {
	svc, db := newFixedSkillService(t)
	bg := context.Background()
	p := access.WithFixedScope(bg, "agent-fixed", "proj")
	q := access.WithFixedScope(bg, "agent-fixed", "other")

	var pIDs []string
	for i := 0; i < 4; i++ {
		sk, err := svc.Save(p, skills.SaveInput{
			Name:        fmt.Sprintf("deploy-p%d", i),
			Description: fmt.Sprintf("deploy project p skill %d", i),
			Procedure:   strings.Repeat("deploy ", 5) + fmt.Sprintf("p%d", i),
		})
		if err != nil {
			t.Fatalf("save p skill %d: %v", i, err)
		}
		if sk.AgentID != "agent-fixed" || !hasProjectTag(sk.Tags, "project:proj") {
			t.Fatalf("p skill identity agent=%q tags=%v", sk.AgentID, sk.Tags)
		}
		pIDs = append(pIDs, sk.ID)
	}
	qSk, err := svc.Save(q, skills.SaveInput{Name: "deploy-q", Description: "deploy project q skill", Procedure: "deploy q steps"})
	if err != nil {
		t.Fatal(err)
	}
	if qSk.AgentID != "agent-fixed" || !hasProjectTag(qSk.Tags, "project:other") {
		t.Fatalf("q skill identity agent=%q tags=%v", qSk.AgentID, qSk.Tags)
	}

	// The project filter must run before LIMIT: four P skills rank ahead, yet
	// Q's single matching skill still occupies the limited result.
	matches, err := svc.Match(q, skills.MatchInput{Query: "deploy", Limit: 1})
	if err != nil || len(matches) != 1 || matches[0].Skill.ID != qSk.ID {
		t.Fatalf("q match=%+v err=%v", matches, err)
	}
	direct, err := db.Skills().Match(q, skills.MatchInput{Query: "deploy", Limit: 1})
	if err != nil || len(direct) != 1 || direct[0].Skill.ID != qSk.ID {
		t.Fatalf("raw store fixed q match=%+v err=%v", direct, err)
	}
	directP, err := db.Skills().Match(p, skills.MatchInput{Query: "deploy", Limit: 1})
	if err != nil || len(directP) != 1 || directP[0].Skill.ID == qSk.ID {
		t.Fatalf("raw store fixed p match=%+v err=%v", directP, err)
	}
	matchesP, err := svc.Match(p, skills.MatchInput{Query: "deploy", Limit: 10})
	if err != nil || len(matchesP) == 0 {
		t.Fatalf("p match=%+v err=%v", matchesP, err)
	}
	for _, m := range matchesP {
		if m.Skill.ID == qSk.ID {
			t.Fatalf("p match leaked q skill: %+v", m)
		}
	}

	for _, id := range pIDs {
		if _, err := svc.Get(q, id); !errors.Is(err, skills.ErrNotFound) {
			t.Fatalf("q get p skill %s err=%v", id, err)
		}
		if _, err := svc.Score(q, id); !errors.Is(err, skills.ErrNotFound) {
			t.Fatalf("q score p skill %s err=%v", id, err)
		}
		if err := svc.RecordUse(q, skills.FeedbackInput{ID: id, Success: true}); !errors.Is(err, skills.ErrNotFound) {
			t.Fatalf("q record p skill %s err=%v", id, err)
		}
	}
	res, err := svc.Delete(q, skills.DeleteInput{Name: "deploy-p0"})
	if err != nil || len(res.Rows) != 0 {
		t.Fatalf("q delete p skill rows=%+v err=%v", res, err)
	}

	before, err := db.Skills().Get(bg, pIDs[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Save(q, skills.SaveInput{Name: before.Name, Description: "OVERWRITE", Procedure: "overwrite", SourceSessions: []string{"q-session"}}); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("same-name cross-project save err=%v", err)
	}
	after, err := db.Skills().Get(bg, pIDs[0])
	if err != nil {
		t.Fatal(err)
	}
	if after.Version != before.Version || after.Description != before.Description || after.Procedure != before.Procedure ||
		strings.Join(after.Tags, ",") != strings.Join(before.Tags, ",") || len(after.SourceSessions) != len(before.SourceSessions) {
		t.Fatalf("rejected save changed row: before=%+v after=%+v", before, after)
	}

	updated, err := svc.Save(p, skills.SaveInput{Name: before.Name, Description: "deploy p updated", Procedure: "updated", SourceSessions: []string{"p-session"}})
	if err != nil {
		t.Fatalf("same-project update: %v", err)
	}
	if updated.ID != before.ID || updated.Version != before.Version+1 || updated.Description != "deploy p updated" ||
		!hasProjectTag(updated.Tags, "project:proj") {
		t.Fatalf("same-project update=%+v", updated)
	}
}

func TestFixedScopeUntaggedSkillDeniedAndLegacyUnchanged(t *testing.T) {
	svc, db := newFixedSkillService(t)
	bg := context.Background()
	raw, err := db.Skills().Upsert(bg, skills.SaveInput{
		AgentID: "agent-fixed", Name: "untagged-skill",
		Description: "UNTAGGED_SKILL_SECRET deploy procedure",
		Procedure:   "1. hidden deploy steps",
		Tags:        []string{"team:x"},
	})
	if err != nil {
		t.Fatal(err)
	}
	scopes := []struct {
		name string
		ctx  context.Context
	}{
		{"P", access.WithFixedScope(bg, "agent-fixed", "proj")},
		{"Q", access.WithFixedScope(bg, "agent-fixed", "other")},
	}
	for _, sc := range scopes {
		if _, err := svc.Get(sc.ctx, raw.ID); !errors.Is(err, skills.ErrNotFound) {
			t.Fatalf("%s get untagged err=%v", sc.name, err)
		}
		if _, err := svc.Score(sc.ctx, raw.ID); !errors.Is(err, skills.ErrNotFound) {
			t.Fatalf("%s score untagged err=%v", sc.name, err)
		}
		if err := svc.RecordUse(sc.ctx, skills.FeedbackInput{ID: raw.ID, Success: true}); !errors.Is(err, skills.ErrNotFound) {
			t.Fatalf("%s record untagged err=%v", sc.name, err)
		}
		matches, err := svc.Match(sc.ctx, skills.MatchInput{Query: "deploy", Limit: 10})
		if err != nil || len(matches) != 0 {
			t.Fatalf("%s match untagged=%+v err=%v", sc.name, matches, err)
		}
		del, err := svc.Delete(sc.ctx, skills.DeleteInput{Name: "untagged-skill"})
		if err != nil || len(del.Rows) != 0 {
			t.Fatalf("%s delete untagged rows=%+v err=%v", sc.name, del, err)
		}
		if _, err := svc.Save(sc.ctx, skills.SaveInput{Name: "untagged-skill", Description: "OVERWRITE", Procedure: "overwrite"}); !errors.Is(err, access.ErrDenied) {
			t.Fatalf("%s save same-name untagged err=%v", sc.name, err)
		}
	}
	got, err := db.Skills().Get(bg, raw.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != raw.Version || got.Description != raw.Description || got.Procedure != raw.Procedure ||
		hasProjectTag(got.Tags, "project:proj") || hasProjectTag(got.Tags, "project:other") {
		t.Fatalf("untagged row changed: %+v", got)
	}
	if _, err := svc.Get(bg, raw.ID); err != nil {
		t.Fatalf("legacy get untagged: %v", err)
	}
	legacyUpdated, err := svc.Save(bg, skills.SaveInput{AgentID: "agent-fixed", Name: "untagged-skill", Description: "legacy update", Procedure: "legacy steps"})
	if err != nil || legacyUpdated.Version != raw.Version+1 {
		t.Fatalf("legacy same-name update=%+v err=%v", legacyUpdated, err)
	}
	if _, err := svc.Get(scopes[0].ctx, raw.ID); !errors.Is(err, skills.ErrNotFound) {
		t.Fatalf("fixed get after legacy update err=%v", err)
	}
}
