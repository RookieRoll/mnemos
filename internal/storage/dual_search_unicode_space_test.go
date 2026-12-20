package storage

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/native"
	"github.com/polyxmedia/mnemos/internal/skills"
)

func TestPGSearchUnicodeWhitespaceMatchesASCII(t *testing.T) {
	b := newDualBackend(t)
	if b.kind != driverPostgres {
		t.Skip("postgres-only unicode whitespace tokenization")
	}
	db := b.open()
	ctx := context.Background()
	now := time.Now().UTC().Add(-time.Minute)

	for _, o := range []*memory.Observation{
		{ID: "uws-obs-x", AgentID: "agent-a", Project: "proj", Title: "x marker", Content: "literal x only", Type: memory.TypePattern, Importance: 5, CreatedAt: now, ValidFrom: now, TrustTier: memory.TrustCurated, SourceKind: memory.SourceUser},
		{ID: "uws-obs-y", AgentID: "agent-a", Project: "proj", Title: "y marker", Content: "literal y only", Type: memory.TypePattern, Importance: 5, CreatedAt: now, ValidFrom: now, TrustTier: memory.TrustCurated, SourceKind: memory.SourceUser},
		{ID: "uws-obs-xy", AgentID: "agent-a", Project: "proj", Title: "x y together", Content: "both x and y", Type: memory.TypePattern, Importance: 5, CreatedAt: now, ValidFrom: now, TrustTier: memory.TrustCurated, SourceKind: memory.SourceUser},
	} {
		if err := db.Observations().Insert(ctx, o); err != nil {
			t.Fatalf("insert observation %s: %v", o.ID, err)
		}
	}

	root := "/unicode-space-root"
	docs := []native.Doc{
		{ID: "uws-nd-x", Path: root + "/x.md", Root: root, Project: "proj", Name: "x doc", Description: "literal x", Body: "only x", Size: 10, ModifiedAt: now},
		{ID: "uws-nd-y", Path: root + "/y.md", Root: root, Project: "proj", Name: "y doc", Description: "literal y", Body: "only y", Size: 10, ModifiedAt: now},
		{ID: "uws-nd-xy", Path: root + "/xy.md", Root: root, Project: "proj", Name: "x y together", Description: "both x and y", Body: "x and y", Size: 10, ModifiedAt: now},
	}
	if err := db.Native().Apply(ctx, docs, nil, now); err != nil {
		t.Fatalf("apply native docs: %v", err)
	}

	for _, sk := range []skills.SaveInput{
		{AgentID: "agent-a", Name: "x skill", Description: "literal x", Procedure: "procedure x", Tags: []string{"project:proj"}},
		{AgentID: "agent-a", Name: "y skill", Description: "literal y", Procedure: "procedure y", Tags: []string{"project:proj"}},
		{AgentID: "agent-a", Name: "x y skill", Description: "both x and y", Procedure: "procedure x and y", Tags: []string{"project:proj"}},
	} {
		if _, err := db.Skills().Upsert(ctx, sk); err != nil {
			t.Fatalf("upsert skill %q: %v", sk.Name, err)
		}
	}

	queries := []string{"x y", "x\u00a0y", "x\u2003y", "x\u3000y", "x\ry"}
	searchObs := func(q string) (map[string]float64, error) {
		res, err := db.Observations().Search(ctx, memory.SearchInput{Query: q, AgentID: "agent-a", Project: "proj", Limit: 10})
		if err != nil {
			return nil, err
		}
		out := map[string]float64{}
		for _, r := range res {
			out[r.Observation.ID] = r.Score
		}
		return out, nil
	}
	searchNative := func(q string) (map[string]float64, error) {
		res, err := db.Native().Search(ctx, q, []string{root}, "proj", false, 10)
		if err != nil {
			return nil, err
		}
		out := map[string]float64{}
		for _, r := range res {
			out[r.ID] = r.Score
		}
		return out, nil
	}
	searchSkills := func(q string) (map[string]float64, error) {
		res, err := db.Skills().Match(ctx, skills.MatchInput{Query: q, AgentID: "agent-a", Project: "proj", Limit: 10})
		if err != nil {
			return nil, err
		}
		out := map[string]float64{}
		for _, r := range res {
			out[r.Skill.ID] = r.Score
		}
		return out, nil
	}
	check := func(store, query string, got map[string]float64, want map[string]float64, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("storage=%s query=%q: %v", store, query, err)
		}
		if len(got) != len(want) {
			t.Fatalf("storage=%s query=%q rows=%d want=%d got=%v", store, query, len(got), len(want), got)
		}
		for id, ws := range want {
			gs, ok := got[id]
			if !ok {
				t.Fatalf("storage=%s query=%q missing %s (got=%v)", store, query, id, got)
			}
			if math.Abs(gs-ws) > 1e-9 {
				t.Fatalf("storage=%s query=%q id=%s score=%v want=%v", store, query, id, gs, ws)
			}
		}
		t.Logf("storage=%s query=%q rows=%d scores_match=true", store, query, len(got))
	}

	wantObs, err := searchObs(queries[0])
	if err != nil || len(wantObs) == 0 {
		t.Fatalf("baseline observation search rows=%d err=%v", len(wantObs), err)
	}
	wantNative, err := searchNative(queries[0])
	if err != nil || len(wantNative) == 0 {
		t.Fatalf("baseline native search rows=%d err=%v", len(wantNative), err)
	}
	wantSkills, err := searchSkills(queries[0])
	if err != nil || len(wantSkills) == 0 {
		t.Fatalf("baseline skill search rows=%d err=%v", len(wantSkills), err)
	}
	for _, q := range queries {
		got, err := searchObs(q)
		check("observations", q, got, wantObs, err)
		got, err = searchNative(q)
		check("native_docs", q, got, wantNative, err)
		got, err = searchSkills(q)
		check("skills", q, got, wantSkills, err)
	}
}
