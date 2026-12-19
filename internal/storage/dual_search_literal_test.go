package storage

import (
	"context"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/native"
	"github.com/polyxmedia/mnemos/internal/skills"
)

func TestDualSearchLiteralMetacharactersDoNotBroadenFullText(t *testing.T) {
	b := newDualBackend(t)
	db := b.open()
	ctx := context.Background()
	now := time.Now().UTC().Add(-time.Minute)
	mkObs := func(id, title, content string) {
		t.Helper()
		o := &memory.Observation{
			ID: id, AgentID: "agent-a", Project: "proj", Title: title, Content: content,
			Type: memory.TypePattern, Importance: 5, CreatedAt: now, ValidFrom: now,
			TrustTier: memory.TrustCurated, SourceKind: memory.SourceUser,
		}
		if err := db.Observations().Insert(ctx, o); err != nil {
			t.Fatalf("insert observation %s: %v", id, err)
		}
	}
	mkObs("lit-obs", `a_b 100% back\slash`, `literal a_b 100% and back\slash token`)
	mkObs("trap-obs", `ab 100 backslash`, `plain ab 100 backslash token`)

	litSkill, err := db.Skills().Upsert(ctx, skills.SaveInput{
		AgentID: "agent-a", Name: `a_b 100% back\slash`, Description: `literal a_b 100% and back\slash`,
		Procedure: "literal token", Tags: []string{"project:proj"},
	})
	if err != nil {
		t.Fatalf("upsert literal skill: %v", err)
	}
	trapSkill, err := db.Skills().Upsert(ctx, skills.SaveInput{
		AgentID: "agent-a", Name: `ab 100 backslash`, Description: `plain ab 100 backslash`,
		Procedure: "plain token", Tags: []string{"project:proj"},
	})
	if err != nil {
		t.Fatalf("upsert trap skill: %v", err)
	}

	root := "/native-literal-root"
	if err := db.Native().Apply(ctx, []native.Doc{
		{ID: "lit-doc", Path: root + "/lit.md", Root: root, Project: "proj", Name: `a_b 100% back\slash`, Description: `literal a_b 100% and back\slash`, Body: `literal a_b 100% and back\slash token`, Size: 10, ModifiedAt: now},
		{ID: "trap-doc", Path: root + "/trap.md", Root: root, Project: "proj", Name: `ab 100 backslash`, Description: `plain ab 100 backslash`, Body: `plain ab 100 backslash token`, Size: 10, ModifiedAt: now},
	}, nil, now); err != nil {
		t.Fatalf("apply native docs: %v", err)
	}

	for _, query := range []string{`a_b`, `100%`, `back\slash`} {
		obs, err := db.Observations().Search(ctx, memory.SearchInput{Query: query, AgentID: "agent-a", Project: "proj", Limit: 10})
		if err != nil {
			t.Fatalf("observation search %q: %v", query, err)
		}
		seenObs := map[string]bool{}
		for _, r := range obs {
			seenObs[r.Observation.ID] = true
		}
		if !seenObs["lit-obs"] || seenObs["trap-obs"] {
			t.Fatalf("backend=%s observation query %q matched lit=%v trap=%v (ids=%v)", b.kind, query, seenObs["lit-obs"], seenObs["trap-obs"], seenObs)
		}

		ms, err := db.Skills().Match(ctx, skills.MatchInput{Query: query, AgentID: "agent-a", Project: "proj", Limit: 10})
		if err != nil {
			t.Fatalf("skill match %q: %v", query, err)
		}
		seenSkill := map[string]bool{}
		for _, m := range ms {
			seenSkill[m.Skill.ID] = true
		}
		if !seenSkill[litSkill.ID] || seenSkill[trapSkill.ID] {
			t.Fatalf("backend=%s skill query %q matched lit=%v trap=%v (ids=%v)", b.kind, query, seenSkill[litSkill.ID], seenSkill[trapSkill.ID], seenSkill)
		}

		hits, err := db.Native().Search(ctx, query, []string{root}, "proj", false, 10)
		if err != nil {
			t.Fatalf("native search %q: %v", query, err)
		}
		seenDoc := map[string]bool{}
		for _, h := range hits {
			seenDoc[h.ID] = true
		}
		if !seenDoc["lit-doc"] || seenDoc["trap-doc"] {
			t.Fatalf("backend=%s native query %q matched lit=%v trap=%v (ids=%v)", b.kind, query, seenDoc["lit-doc"], seenDoc["trap-doc"], seenDoc)
		}
		t.Logf("backend=%s query=%q observations=trap_absent skills=trap_absent native=trap_absent", b.kind, query)
	}
}
