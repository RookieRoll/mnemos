package storage_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func TestListTitleIndexSharedFixedScopeEightTypesAndIsolation(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "title-shared.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := db.Observations()
	reader, ok := store.(interface {
		ListTitleIndex(context.Context, string, string, int) ([]memory.Observation, error)
	})
	if !ok {
		t.Fatal("store does not expose ListTitleIndex")
	}
	now := time.Now().UTC()
	past := now.Add(-time.Hour)
	future := now.Add(time.Hour)

	insert := func(o *memory.Observation) {
		t.Helper()
		if o.CreatedAt.IsZero() {
			o.CreatedAt = past
		}
		if o.ValidFrom.IsZero() {
			o.ValidFrom = past
		}
		if o.Importance == 0 {
			o.Importance = 5
		}
		if err := store.Insert(ctx, o); err != nil {
			t.Fatalf("insert %s: %v", o.ID, err)
		}
	}

	// Own rows: project + global; both visible in plain and shared contexts.
	insert(&memory.Observation{ID: "own-proj", AgentID: "bot-b", Project: "proj", Title: "OWN PROJECT", Content: "own", Type: memory.TypeContext, Importance: 7, SourceKind: memory.SourceAgentInference, TrustTier: memory.TrustCurated})
	insert(&memory.Observation{ID: "own-global", AgentID: "bot-b", Project: "", Title: "OWN GLOBAL", Content: "global", Type: memory.TypeContext, Importance: 9, SourceKind: memory.SourceAgentInference, TrustTier: memory.TrustCurated})

	// Other Bot's eight valid shareable formal types.
	sharedIDs := []string{}
	for i, typ := range memory.SharedKnowledgeTypes {
		id := "shared-" + string(typ)
		sharedIDs = append(sharedIDs, id)
		o := &memory.Observation{
			ID: id, AgentID: "bot-a", Project: "proj",
			Title: "SHARED " + string(typ), Content: "shared body", Type: typ,
			Importance: 6 + i%3, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
			Pinned: typ == memory.TypeArchitecture, CreatedAt: past.Add(time.Duration(i) * time.Minute),
		}
		insert(o)
	}

	// Forbidden foreign rows: private types, wrong tier/source, not live, other project.
	for _, typ := range []memory.ObsType{memory.TypePreference, memory.TypeContext, memory.TypeEpisodic, memory.TypeDream} {
		insert(&memory.Observation{ID: "private-" + string(typ), AgentID: "bot-a", Project: "proj", Title: "PRIVATE " + string(typ), Content: "private", Type: typ, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated})
	}
	insert(&memory.Observation{ID: "foreign-raw", AgentID: "bot-a", Project: "proj", Title: "FOREIGN RAW", Content: "raw", Type: memory.TypePattern, SourceKind: memory.SourceAgentInference, TrustTier: memory.TrustRaw})
	insert(&memory.Observation{ID: "foreign-skill", AgentID: "bot-a", Project: "proj", Title: "FOREIGN SKILL", Content: "skill", Type: memory.TypePattern, SourceKind: memory.SourceUser, TrustTier: memory.TrustSkill})
	insert(&memory.Observation{ID: "foreign-nonuser", AgentID: "bot-a", Project: "proj", Title: "FOREIGN NONUSER", Content: "nonuser", Type: memory.TypePattern, SourceKind: memory.SourceAgentInference, TrustTier: memory.TrustCurated})
	insert(&memory.Observation{ID: "foreign-import", AgentID: "bot-a", Project: "proj", Title: "FOREIGN IMPORT", Content: "import", Type: memory.TypePattern, SourceKind: memory.SourceImport, TrustTier: memory.TrustCurated})
	expired := past
	invalidated := past
	insert(&memory.Observation{ID: "foreign-expired", AgentID: "bot-a", Project: "proj", Title: "FOREIGN EXPIRED", Content: "expired", Type: memory.TypePattern, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated, ValidUntil: &expired})
	insert(&memory.Observation{ID: "foreign-invalidated", AgentID: "bot-a", Project: "proj", Title: "FOREIGN INVALIDATED", Content: "invalidated", Type: memory.TypePattern, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated, InvalidatedAt: &invalidated})
	insert(&memory.Observation{ID: "foreign-future", AgentID: "bot-a", Project: "proj", Title: "FOREIGN FUTURE", Content: "future", Type: memory.TypePattern, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated, ValidFrom: future})
	insert(&memory.Observation{ID: "foreign-otherproject", AgentID: "bot-a", Project: "other", Title: "FOREIGN OTHER PROJECT", Content: "other", Type: memory.TypePattern, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated})

	sharedCtx := access.WithSharedProjectRead(access.WithFixedScope(ctx, "bot-b", "proj"))
	rows, err := reader.ListTitleIndex(sharedCtx, "bot-b", "proj", 100)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]memory.Observation{}
	for _, r := range rows {
		byID[r.ID] = r
	}
	for _, id := range sharedIDs {
		got, ok := byID[id]
		if !ok {
			t.Fatalf("shared title %s missing; got %v", id, keysOf(byID))
		}
		if got.AgentID != "bot-a" || got.Title != "SHARED "+string(got.Type) || len(got.ID) == 0 {
			t.Fatalf("shared title lost identity fields: %+v", got)
		}
		if got.SourceKind != memory.SourceUser || got.TrustTier != memory.TrustCurated {
			t.Fatalf("shared title lost provenance fields: %+v", got)
		}
	}
	for _, id := range []string{"own-proj", "own-global"} {
		if _, ok := byID[id]; !ok {
			t.Fatalf("own title %s missing", id)
		}
	}
	for id := range byID {
		switch id {
		case "own-proj", "own-global":
		default:
			if len(id) < 7 || id[:7] != "shared-" {
				t.Fatalf("forbidden title leaked: %s", id)
			}
		}
	}
	// Pinned shared architecture first; same-project rows before own global.
	if rows[0].ID != "shared-architecture" || !rows[0].Pinned {
		t.Fatalf("pinned shared title not first: %+v", rows[0])
	}
	pos := map[string]int{}
	for i, r := range rows {
		pos[r.ID] = i
	}
	if pos["own-proj"] > pos["own-global"] {
		t.Fatalf("same-project title must precede global: own=%d global=%d", pos["own-proj"], pos["own-global"])
	}

	// Plain fixed scope stays author-isolated.
	plainCtx := access.WithFixedScope(ctx, "bot-b", "proj")
	plainRows, err := reader.ListTitleIndex(plainCtx, "bot-b", "proj", 100)
	if err != nil {
		t.Fatal(err)
	}
	plain := map[string]bool{}
	for _, r := range plainRows {
		plain[r.ID] = true
	}
	if !plain["own-proj"] || !plain["own-global"] || len(plain) != 2 {
		t.Fatalf("plain fixed title index leaked or missed rows: %v", keysOfBool(plain))
	}
}

func keysOf(m map[string]memory.Observation) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func keysOfBool(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
