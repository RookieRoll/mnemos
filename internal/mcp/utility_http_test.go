package mcp_test

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/memory"
)

func TestHTTPSearchUtilityFactorEnabledAndBounded(t *testing.T) {
	env := newHTTPTestEnv(t, []string{httpAgentA}, time.Minute)
	client := env.connect(httpAgentA)
	now := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	o := &memory.Observation{
		ID: "http-util-01", AgentID: httpAgentA, Project: "proj", Title: "utility http probe", Content: "utilityhttpprobe",
		Type: memory.TypePattern, Importance: 5, CreatedAt: now, ValidFrom: now,
		SourceKind: memory.SourceAgentInference, TrustTier: memory.TrustCurated,
	}
	if err := env.db.Observations().Insert(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := env.db.Observations().BumpAccess(context.Background(), o.ID); err != nil {
			t.Fatal(err)
		}
	}
	// Seed 3 exposures + 3 explicit selections through existing tables.
	for i := 0; i < 3; i++ {
		if _, err := env.db.SQL().Exec(`INSERT INTO injections(id,kind,ref_id,channel,agent_id,project,session_id,created_at) VALUES(?,?,?,?,?,?,?,?)`,
			"http-inj-"+string(rune('a'+i)), "observation", o.ID, "context", httpAgentA, "proj", nil, now); err != nil {
			t.Fatal(err)
		}
		if _, err := env.db.SQL().Exec(`INSERT INTO delivery_events(id,created_at,channel,host_session_id,session_id,agent_id,project,arm,policy_version,candidate_count,candidate_ids,displayed_ids,host_confirmed,chars,selected_ids) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,0,?,?)`,
			"http-dec-"+string(rune('a'+i)), now, "prompt_hook", nil, nil, httpAgentA, "proj", "push", "v1", 1, `["`+o.ID+`"]`, "[]", 1, `["`+o.ID+`"]`); err != nil {
			t.Fatal(err)
		}
	}

	// Default off: no utility_factor field.
	off := mustHTTPToolJSON(t, client, "mnemos_search", map[string]any{"query": "utilityhttpprobe", "project": "proj"})
	offHits, _ := off["results"].([]any)
	if len(offHits) != 1 {
		t.Fatalf("off hits=%v", offHits)
	}
	if _, exists := offHits[0].(map[string]any)["utility_factor"]; exists {
		t.Fatalf("default off search exposed utility_factor: %v", offHits[0])
	}

	// Enable on a fresh server with the same database.
	env.base.Memory = memory.NewService(memory.Config{Store: env.db.Observations(), UtilityEnabled: true})
	env.base.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	env.startServer([]string{httpAgentA})
	client = env.connect(httpAgentA)
	on := mustHTTPToolJSON(t, client, "mnemos_search", map[string]any{"query": "utilityhttpprobe", "project": "proj"})
	onHits, _ := on["results"].([]any)
	if len(onHits) != 1 {
		t.Fatalf("on hits=%v", onHits)
	}
	factor, ok := onHits[0].(map[string]any)["utility_factor"].(float64)
	if !ok || factor < memory.UtilityMinMultiplier || factor > memory.UtilityMaxMultiplier {
		t.Fatalf("utility_factor missing or out of bounds: %v", onHits[0])
	}
}
