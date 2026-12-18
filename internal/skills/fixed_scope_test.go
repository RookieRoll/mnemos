package skills_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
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

func TestFixedScopeSkillFirstProjectTagOwnership(t *testing.T) {
	svc, db := newFixedSkillService(t)
	bg := context.Background()
	p := access.WithFixedScope(bg, "agent-fixed", "proj")
	q := access.WithFixedScope(bg, "agent-fixed", "other")
	empty := access.WithFixedScope(bg, "agent-fixed", "")

	seedRaw := func(name string, tags []string) *skills.Skill {
		t.Helper()
		sk, err := db.Skills().Upsert(bg, skills.SaveInput{
			AgentID: "agent-fixed", Name: name,
			Description: "SECRET_" + name, Procedure: "1. secret steps",
			Tags: tags, SourceSessions: []string{"seed-session"},
		})
		if err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
		return sk
	}
	snapshot := func(id string) *skills.Skill {
		t.Helper()
		row, err := db.Skills().Get(bg, id)
		if err != nil {
			t.Fatalf("snapshot %s: %v", id, err)
		}
		return row
	}
	assertUnchanged := func(label, id string, want *skills.Skill) {
		t.Helper()
		got := snapshot(id)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s changed row: got=%+v want=%+v", label, got, want)
		}
	}
	assertNoMatch := func(label string, res *skills.MergeResult, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s merge err=%v", label, err)
		}
		if res == nil || res.Keeper != nil || len(res.Superseded) != 0 {
			t.Fatalf("%s merge leaked rows: %+v", label, res)
		}
	}

	multi := []struct {
		name             string
		tags             []string
		ownerCtx         context.Context
		ownerProject     string
		secondaryCtx     context.Context
		secondaryProject string
	}{
		{"order-pq", []string{"project:proj", "project:other"}, p, "proj", q, "other"},
		{"order-qp", []string{"project:other", "project:proj"}, q, "other", p, "proj"},
	}
	seeded := make(map[string]*skills.Skill)
	for _, tc := range multi {
		t.Run(tc.name, func(t *testing.T) {
			sk := seedRaw(tc.name, tc.tags)
			seeded[tc.name] = sk
			before := snapshot(sk.ID)

			got, err := svc.Get(tc.ownerCtx, sk.ID)
			if err != nil || !reflect.DeepEqual(got, before) {
				t.Fatalf("owner %s get got=%+v err=%v", tc.ownerProject, got, err)
			}
			if _, err := svc.Get(tc.secondaryCtx, sk.ID); !errors.Is(err, skills.ErrNotFound) {
				t.Fatalf("secondary %s get err=%v", tc.secondaryProject, err)
			}
			assertUnchanged(tc.name+" after get", sk.ID, before)

			// Merge preview and execution must reject the secondary project without
			// exposing the row or writing anything.
			res, err := svc.Merge(tc.secondaryCtx, skills.MergeInput{Name: tc.name, DryRun: true})
			assertNoMatch(tc.name+" secondary preview", res, err)
			res, err = svc.Merge(tc.secondaryCtx, skills.MergeInput{Name: tc.name})
			assertNoMatch(tc.name+" secondary execute", res, err)
			if _, err := svc.Merge(tc.secondaryCtx, skills.MergeInput{Name: tc.name, KeepVersion: 1}); err == nil || !strings.Contains(err.Error(), "no match at version 1") {
				t.Fatalf("secondary merge keep version err=%v", err)
			}
			del, err := svc.Delete(tc.secondaryCtx, skills.DeleteInput{Name: tc.name, DryRun: true})
			if err != nil || len(del.Rows) != 0 {
				t.Fatalf("secondary delete preview rows=%+v err=%v", del, err)
			}
			del, err = svc.Delete(tc.secondaryCtx, skills.DeleteInput{Name: tc.name})
			if err != nil || len(del.Rows) != 0 {
				t.Fatalf("secondary delete rows=%+v err=%v", del, err)
			}
			assertUnchanged(tc.name+" after secondary operations", sk.ID, before)

			res, err = svc.Merge(tc.ownerCtx, skills.MergeInput{Name: tc.name, DryRun: true})
			if err != nil || res == nil || res.Keeper == nil || res.Keeper.ID != sk.ID || len(res.Superseded) != 0 {
				t.Fatalf("owner merge preview res=%+v err=%v", res, err)
			}
			res, err = svc.Merge(tc.ownerCtx, skills.MergeInput{Name: tc.name})
			if err != nil || res == nil || res.Keeper == nil || res.Keeper.ID != sk.ID || len(res.Superseded) != 0 {
				t.Fatalf("owner merge execute res=%+v err=%v", res, err)
			}
			assertUnchanged(tc.name+" after owner merge", sk.ID, before)
		})
	}

	// Untagged and empty-project-tag rows are never visible or mutable under a
	// fixed scope, including via Merge preview/execution and Delete.
	for _, tc := range []struct {
		name string
		tags []string
	}{
		{"untagged", []string{"team:x"}},
		{"empty-project-tag", []string{"project:"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sk := seedRaw(tc.name, tc.tags)
			before := snapshot(sk.ID)
			for _, sc := range []struct {
				name string
				ctx  context.Context
			}{{"P", p}, {"Q", q}} {
				if _, err := svc.Get(sc.ctx, sk.ID); !errors.Is(err, skills.ErrNotFound) {
					t.Fatalf("%s get err=%v", sc.name, err)
				}
				res, err := svc.Merge(sc.ctx, skills.MergeInput{Name: tc.name, DryRun: true})
				assertNoMatch(sc.name+" preview", res, err)
				res, err = svc.Merge(sc.ctx, skills.MergeInput{Name: tc.name})
				assertNoMatch(sc.name+" execute", res, err)
				if _, err := svc.Merge(sc.ctx, skills.MergeInput{Name: tc.name, KeepVersion: 1}); err == nil {
					t.Fatalf("%s merge keep version unexpectedly matched", sc.name)
				}
				for _, dry := range []bool{true, false} {
					del, err := svc.Delete(sc.ctx, skills.DeleteInput{Name: tc.name, DryRun: dry})
					if err != nil || len(del.Rows) != 0 {
						t.Fatalf("%s delete dry=%v rows=%+v err=%v", sc.name, dry, del, err)
					}
				}
				assertUnchanged(sc.name+" after operations", sk.ID, before)
			}
		})
	}

	t.Run("empty fixed project denied", func(t *testing.T) {
		sk := seeded["order-pq"]
		before := snapshot(sk.ID)
		if _, err := svc.Get(empty, sk.ID); !errors.Is(err, skills.ErrNotFound) {
			t.Fatalf("empty fixed get err=%v", err)
		}
		if _, err := svc.Select(empty, sk.Name, skills.Scope{}); !errors.Is(err, access.ErrDenied) {
			t.Fatalf("empty fixed select err=%v", err)
		}
		if res, err := svc.Merge(empty, skills.MergeInput{Name: sk.Name}); !errors.Is(err, access.ErrDenied) {
			t.Fatalf("empty fixed merge res=%+v err=%v", res, err)
		}
		if del, err := svc.Delete(empty, skills.DeleteInput{Name: sk.Name}); !errors.Is(err, access.ErrDenied) {
			t.Fatalf("empty fixed delete res=%+v err=%v", del, err)
		}
		assertUnchanged("empty fixed scope", sk.ID, before)
	})

	t.Run("same-project update and delete positive", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			ctx  context.Context
			tag  string
		}{
			{"proj", p, "project:proj"},
			{"other", q, "project:other"},
		} {
			ownName := "own-" + tc.name
			saved, err := svc.Save(tc.ctx, skills.SaveInput{Name: ownName, Description: "v1", Procedure: "1. own", SourceSessions: []string{"own-session"}})
			if err != nil || !hasProjectTag(saved.Tags, tc.tag) {
				t.Fatalf("%s save own=%+v err=%v", tc.name, saved, err)
			}
			updated, err := svc.Save(tc.ctx, skills.SaveInput{Name: ownName, Description: "v2", Procedure: "2. own"})
			if err != nil || updated.ID != saved.ID || updated.Version != saved.Version+1 || !hasProjectTag(updated.Tags, tc.tag) {
				t.Fatalf("%s update own=%+v err=%v", tc.name, updated, err)
			}
			preview, err := svc.Delete(tc.ctx, skills.DeleteInput{Name: ownName, DryRun: true})
			if err != nil || len(preview.Rows) != 1 || preview.Rows[0].ID != saved.ID {
				t.Fatalf("%s delete preview=%+v err=%v", tc.name, preview, err)
			}
			del, err := svc.Delete(tc.ctx, skills.DeleteInput{Name: ownName})
			if err != nil || len(del.Rows) != 1 || del.Rows[0].ID != saved.ID {
				t.Fatalf("%s delete=%+v err=%v", tc.name, del, err)
			}
			if _, err := svc.Get(tc.ctx, saved.ID); !errors.Is(err, skills.ErrNotFound) {
				t.Fatalf("%s get after delete err=%v", tc.name, err)
			}
		}

		ownerMulti := seedRaw("owner-multitag", []string{"project:proj", "project:other"})
		del, err := svc.Delete(p, skills.DeleteInput{Name: ownerMulti.Name})
		if err != nil || len(del.Rows) != 1 || del.Rows[0].ID != ownerMulti.ID {
			t.Fatalf("owner primary project delete multi-tag rows=%+v err=%v", del, err)
		}
		if _, err := svc.Get(p, ownerMulti.ID); !errors.Is(err, skills.ErrNotFound) {
			t.Fatalf("owner multi-tag get after delete err=%v", err)
		}
	})

	t.Run("legacy configuration unchanged", func(t *testing.T) {
		sk := seeded["order-pq"]
		before := snapshot(sk.ID)
		if _, err := svc.Get(bg, sk.ID); err != nil {
			t.Fatalf("legacy get: %v", err)
		}
		// Legacy (non-fixed) project filters keep matching any matching project
		// tag, including the secondary one on old multi-tag rows.
		res, err := svc.Merge(bg, skills.MergeInput{Name: sk.Name, Scope: skills.Scope{AgentID: "agent-fixed", Project: "other"}, DryRun: true})
		if err != nil || res == nil || res.Keeper == nil || res.Keeper.ID != sk.ID {
			t.Fatalf("legacy merge preview=%+v err=%v", res, err)
		}
		del, err := svc.Delete(bg, skills.DeleteInput{Name: sk.Name, Scope: skills.Scope{AgentID: "agent-fixed", Project: "other"}, DryRun: true})
		if err != nil || len(del.Rows) != 1 || del.Rows[0].ID != sk.ID {
			t.Fatalf("legacy delete preview=%+v err=%v", del, err)
		}
		assertUnchanged("legacy preview", sk.ID, before)
	})
}
