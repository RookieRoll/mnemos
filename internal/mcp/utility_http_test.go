package mcp_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"math"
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

func TestHTTPSearchSharedUtilityFactorNeutralAndOwnFeedbackScoped(t *testing.T) {
	env := newHTTPTestEnv(t, []string{httpAgentA, httpAgentB}, time.Minute)
	now := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	shared := &memory.Observation{
		ID: "http-shared-util", AgentID: httpAgentA, Project: "proj",
		Title: "shared utility http", Content: "sharedutilityhttp formal knowledge",
		Type: memory.TypePattern, Importance: 6, CreatedAt: now, ValidFrom: now,
		SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
	}
	if err := env.db.Observations().Insert(context.Background(), shared); err != nil {
		t.Fatal(err)
	}
	seed := func(id string, agent, project string, exposures, selections int) {
		t.Helper()
		for i := 0; i < exposures; i++ {
			if _, err := env.db.SQL().Exec(`INSERT INTO injections(id,kind,ref_id,channel,agent_id,project,session_id,created_at) VALUES(?,?,?,?,?,?,?,?)`,
				fmt.Sprintf("%s-%s-%s-exp-%d-%d", id, agent, project, exposures, i), "observation", id, "context", agent, project, nil, now); err != nil {
				t.Fatal(err)
			}
		}
		for i := 0; i < selections; i++ {
			if _, err := env.db.SQL().Exec(`INSERT INTO delivery_events(id,created_at,channel,host_session_id,session_id,agent_id,project,arm,policy_version,candidate_count,candidate_ids,displayed_ids,host_confirmed,chars,selected_ids) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,0,?,?)`,
				fmt.Sprintf("%s-%s-%s-sel-%d-%d", id, agent, project, selections, i), now, "prompt_hook", nil, nil, agent, project, "push", "v1", 1, `["`+id+`"]`, "[]", 1, `["`+id+`"]`); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Bot A's own feedback makes the record positive for A only.
	seed(shared.ID, httpAgentA, "proj", 3, 3)

	// Default off baseline for shared reader B.
	offB := env.connect(httpAgentB)
	offOut := mustHTTPToolJSON(t, offB, "mnemos_search", map[string]any{"query": "sharedutilityhttp", "project": "proj"})
	offHits, _ := offOut["results"].([]any)
	if len(offHits) == 0 {
		t.Fatalf("off shared search empty: %v", offOut)
	}
	offScore := offHits[0].(map[string]any)["score"].(float64)

	env.base.Memory = memory.NewService(memory.Config{Store: env.db.Observations(), UtilityEnabled: true})
	env.base.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	env.startServer([]string{httpAgentA, httpAgentB})
	clientA := env.connect(httpAgentA)
	clientB := env.connect(httpAgentB)

	sharedOut := mustHTTPToolJSON(t, clientB, "mnemos_search", map[string]any{"query": "sharedutilityhttp", "project": "proj"})
	sharedHits, _ := sharedOut["results"].([]any)
	if len(sharedHits) == 0 {
		t.Fatalf("shared on search empty: %v", sharedOut)
	}
	sharedHit := sharedHits[0].(map[string]any)
	if sharedHit["id"] != shared.ID || sharedHit["utility_factor"] != 1.0 {
		t.Fatalf("shared record from bot-a must stay neutral for bot-b: %v", sharedHit)
	}
	if score := sharedHit["score"].(float64); math.Abs(score-offScore) > 1e-9 {
		t.Fatalf("shared record score changed by another Bot feedback: on=%v off=%v", score, offScore)
	}

	ownOut := mustHTTPToolJSON(t, clientA, "mnemos_search", map[string]any{"query": "sharedutilityhttp", "project": "proj"})
	ownHits, _ := ownOut["results"].([]any)
	if len(ownHits) == 0 {
		t.Fatalf("own search empty: %v", ownOut)
	}
	ownHit := ownHits[0].(map[string]any)
	if ownHit["id"] != shared.ID || ownHit["utility_factor"] != 1.05 {
		t.Fatalf("bot-a own feedback factor=%v want 1.05: %v", ownHit["utility_factor"], ownHit)
	}

	// Other Bot and other project noise must not change A's own factor.
	seed(shared.ID, httpAgentB, "proj", 5, 0)
	seed(shared.ID, httpAgentA, "otherproj", 5, 0)
	ownOut = mustHTTPToolJSON(t, clientA, "mnemos_search", map[string]any{"query": "sharedutilityhttp", "project": "proj"})
	ownHits, _ = ownOut["results"].([]any)
	if len(ownHits) == 0 || ownHits[0].(map[string]any)["utility_factor"] != 1.05 {
		t.Fatalf("cross-Bot/project noise changed A factor: %v", ownOut)
	}
}
