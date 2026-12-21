package mcp_test

import (
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestSaveCorrectConventionProvenanceDefaultsNeverShareUnlessBothExplicit(t *testing.T) {
	env := newHTTPTestEnvWithProfile(t, "maintenance", []string{httpAgentA, httpAgentB}, time.Minute)
	clientA := env.connect(httpAgentA)
	clientB := env.connect(httpAgentB)

	type combo struct {
		name       string
		source     string
		trust      string
		wantSource string
		wantTrust  string
		wantShared bool
		wantAuthor bool
	}
	combos := []combo{
		{"only_source_user", "user", "", "user", "skill", false, true},
		{"only_trust_curated", "", "curated", "agent_inference", "curated", false, true},
		{"both_omitted", "", "", "agent_inference", "curated", false, true},
		{"explicit_user_curated", "user", "curated", "user", "curated", true, true},
		{"omitted_source_skill", "", "skill", "agent_inference", "raw", false, false},
	}
	tools := []struct {
		name string
		args func(token, title string, c combo) map[string]any
	}{
		{
			name: "mnemos_save",
			args: func(token, title string, c combo) map[string]any {
				a := map[string]any{"title": title, "content": token + " save provenance body", "type": "pattern", "project": "proj"}
				if c.source != "" {
					a["source_kind"] = c.source
				}
				if c.trust != "" {
					a["trust_tier"] = c.trust
				}
				return a
			},
		},
		{
			name: "mnemos_correct",
			args: func(token, title string, c combo) map[string]any {
				a := map[string]any{"title": title, "tried": token + " old", "wrong_because": "provenance", "fix": token + " fixed", "project": "proj"}
				if c.source != "" {
					a["source_kind"] = c.source
				}
				if c.trust != "" {
					a["trust_tier"] = c.trust
				}
				return a
			},
		},
		{
			name: "mnemos_convention",
			args: func(token, title string, c combo) map[string]any {
				a := map[string]any{"title": title, "rule": token + " convention provenance rule", "project": "proj"}
				if c.source != "" {
					a["source_kind"] = c.source
				}
				if c.trust != "" {
					a["trust_tier"] = c.trust
				}
				return a
			},
		},
	}

	search := func(client *mcpsdk.ClientSession, token string, includeRaw bool) map[string]map[string]any {
		t.Helper()
		args := map[string]any{"query": token, "project": "proj"}
		if includeRaw {
			args["include_raw"] = true
		}
		out := mustHTTPToolJSON(t, client, "mnemos_search", args)
		results, _ := out["results"].([]any)
		hits := map[string]map[string]any{}
		for _, raw := range results {
			hit := raw.(map[string]any)
			id, _ := hit["id"].(string)
			hits[id] = hit
		}
		return hits
	}

	for ci, c := range combos {
		for ti, tool := range tools {
			t.Run(tool.name+"/"+c.name, func(t *testing.T) {
				token := "provhttp" + string(rune('a'+ci)) + string(rune('a'+ti)) + "token"
				title := "PROV " + tool.name + " " + c.name
				res := mustHTTPToolJSON(t, clientA, tool.name, tool.args(token, title, c))
				id, _ := res["id"].(string)
				if id == "" {
					t.Fatalf("%s returned no id: %v", tool.name, res)
				}
				// Author raw-inclusive read sees the record with the clamped
				// provenance; default search sees it unless it was raw-tier.
				authorRaw := search(clientA, token, true)
				hit, ok := authorRaw[id]
				if !ok {
					t.Fatalf("author include_raw search missed %s: %v", id, authorRaw)
				}
				if hit["source_kind"] != c.wantSource || hit["trust_tier"] != c.wantTrust {
					t.Fatalf("hit provenance=%v/%v want %s/%s", hit["source_kind"], hit["trust_tier"], c.wantSource, c.wantTrust)
				}
				authorDefault := search(clientA, token, false)
				_, authorFound := authorDefault[id]
				if authorFound != c.wantAuthor {
					t.Fatalf("author default search found=%v want %v", authorFound, c.wantAuthor)
				}
				shared := search(clientB, token, false)
				_, sharedFound := shared[id]
				if sharedFound != c.wantShared {
					t.Fatalf("cross-bot shared search found=%v want %v (hits=%v)", sharedFound, c.wantShared, shared)
				}
			})
		}
	}
}
