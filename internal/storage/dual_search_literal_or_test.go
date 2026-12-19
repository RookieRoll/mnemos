package storage

import (
	"context"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/native"
	"github.com/polyxmedia/mnemos/internal/skills"
)

func TestDualSearchLiteralTokensKeepTokenORAndScope(t *testing.T) {
	b := newDualBackend(t)
	db := b.open()
	ctx := context.Background()
	now := time.Now().UTC().Add(-time.Minute)

	mkObs := func(id, agent, project, title, content string) {
		t.Helper()
		if err := db.Observations().Insert(ctx, &memory.Observation{
			ID: id, AgentID: agent, Project: project, Title: title, Content: content,
			Type: memory.TypePattern, Importance: 5, CreatedAt: now, ValidFrom: now,
			TrustTier: memory.TrustCurated, SourceKind: memory.SourceUser,
		}); err != nil {
			t.Fatalf("insert observation %s: %v", id, err)
		}
	}
	mkObs("or-user", "agent-a", "proj", "user_name note", "literal user_name only")
	mkObs("or-order", "agent-a", "proj", "order_id note", "literal order_id only")
	mkObs("or-alpha", "agent-a", "proj", "alpha note", "plain alpha word")
	mkObs("or-trap", "agent-a", "proj", "user name order id", "user name and order id without metacharacters")
	mkObs("or-other-project", "agent-a", "other", "user_name note", "literal user_name other project")
	mkObs("or-other-agent", "agent-b", "proj", "user_name note", "literal user_name other agent")

	mkSkill := func(agent, project, name, desc string) string {
		t.Helper()
		s, err := db.Skills().Upsert(ctx, skills.SaveInput{
			AgentID: agent, Name: name, Description: desc, Procedure: "procedure " + desc,
			Tags: []string{"project:" + project},
		})
		if err != nil {
			t.Fatalf("upsert skill %s: %v", name, err)
		}
		return s.ID
	}
	skUser := mkSkill("agent-a", "proj", "user_name skill", "literal user_name only")
	skOrder := mkSkill("agent-a", "proj", "order_id skill", "literal order_id only")
	skAlpha := mkSkill("agent-a", "proj", "alpha skill", "plain alpha word")
	skTrap := mkSkill("agent-a", "proj", "user name order id", "user name and order id without metacharacters")
	skOtherProject := mkSkill("agent-a", "other", "user_name other", "literal user_name other project")
	skOtherAgent := mkSkill("agent-b", "proj", "user_name other", "literal user_name other agent")

	root, otherRoot := "/literal-or-root", "/literal-or-other-root"
	docs := []native.Doc{
		{ID: "or-doc-user", Path: root + "/user.md", Root: root, Project: "proj", Name: "user_name note", Description: "literal user_name only", Body: "literal user_name only", Size: 10, ModifiedAt: now},
		{ID: "or-doc-order", Path: root + "/order.md", Root: root, Project: "proj", Name: "order_id note", Description: "literal order_id only", Body: "literal order_id only", Size: 10, ModifiedAt: now},
		{ID: "or-doc-alpha", Path: root + "/alpha.md", Root: root, Project: "proj", Name: "alpha note", Description: "plain alpha word", Body: "plain alpha word", Size: 10, ModifiedAt: now},
		{ID: "or-doc-trap", Path: root + "/trap.md", Root: root, Project: "proj", Name: "user name order id", Description: "user name and order id without metacharacters", Body: "user name and order id", Size: 10, ModifiedAt: now},
		{ID: "or-doc-other-project", Path: root + "/other-project.md", Root: root, Project: "other", Name: "user_name other", Description: "literal user_name other project", Body: "literal user_name other project", Size: 10, ModifiedAt: now},
		{ID: "or-doc-other-root", Path: otherRoot + "/other-root.md", Root: otherRoot, Project: "proj", Name: "user_name other", Description: "literal user_name other root", Body: "literal user_name other root", Size: 10, ModifiedAt: now},
	}
	if err := db.Native().Apply(ctx, docs, nil, now); err != nil {
		t.Fatalf("apply native docs: %v", err)
	}

	checkIDs := func(label, query string, got map[string]bool, want, forbid []string) {
		t.Helper()
		for _, id := range want {
			if !got[id] {
				t.Fatalf("backend=%s label=%s query=%q missing %s (got=%v)", b.kind, label, query, id, got)
			}
		}
		for _, id := range forbid {
			if got[id] {
				t.Fatalf("backend=%s label=%s query=%q unexpectedly matched %s (got=%v)", b.kind, label, query, id, got)
			}
		}
	}

	for _, tc := range []struct {
		label, query string
		obsWant      []string
		obsForbid    []string
		skWant       []string
		skForbid     []string
		docWant      []string
		docForbid    []string
	}{
		{
			label:     "two literal tokens hit separate rows",
			query:     "user_name order_id",
			obsWant:   []string{"or-user", "or-order"},
			obsForbid: []string{"or-trap", "or-alpha", "or-other-project", "or-other-agent"},
			skWant:    []string{skUser, skOrder},
			skForbid:  []string{skTrap, skAlpha, skOtherProject, skOtherAgent},
			docWant:   []string{"or-doc-user", "or-doc-order"},
			docForbid: []string{"or-doc-trap", "or-doc-alpha", "or-doc-other-project", "or-doc-other-root"},
		},
		{
			label:     "plain token OR literal token",
			query:     "alpha user_name",
			obsWant:   []string{"or-alpha", "or-user"},
			obsForbid: []string{"or-trap", "or-order", "or-other-project", "or-other-agent"},
			skWant:    []string{skAlpha, skUser},
			skForbid:  []string{skTrap, skOrder, skOtherProject, skOtherAgent},
			docWant:   []string{"or-doc-alpha", "or-doc-user"},
			docForbid: []string{"or-doc-trap", "or-doc-order", "or-doc-other-project", "or-doc-other-root"},
		},
	} {
		obs, err := db.Observations().Search(ctx, memory.SearchInput{Query: tc.query, AgentID: "agent-a", Project: "proj", Limit: 5})
		if err != nil {
			t.Fatalf("backend=%s label=%s observation search: %v", b.kind, tc.label, err)
		}
		gotObs := map[string]bool{}
		for _, r := range obs {
			gotObs[r.Observation.ID] = true
		}
		checkIDs("observations", tc.query, gotObs, tc.obsWant, tc.obsForbid)

		ms, err := db.Skills().Match(ctx, skills.MatchInput{Query: tc.query, AgentID: "agent-a", Project: "proj", Limit: 5})
		if err != nil {
			t.Fatalf("backend=%s label=%s skill match: %v", b.kind, tc.label, err)
		}
		gotSkills := map[string]bool{}
		for _, m := range ms {
			gotSkills[m.Skill.ID] = true
		}
		checkIDs("skills", tc.query, gotSkills, tc.skWant, tc.skForbid)

		hits, err := db.Native().Search(ctx, tc.query, []string{root}, "proj", false, 5)
		if err != nil {
			t.Fatalf("backend=%s label=%s native search: %v", b.kind, tc.label, err)
		}
		gotDocs := map[string]bool{}
		for _, h := range hits {
			gotDocs[h.ID] = true
		}
		checkIDs("native", tc.query, gotDocs, tc.docWant, tc.docForbid)
		t.Logf("backend=%s label=%s query=%q observations=%d skills=%d native=%d trap_absent=true scope_filtered=true", b.kind, tc.label, tc.query, len(gotObs), len(gotSkills), len(gotDocs))
	}
}
