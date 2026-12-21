package mcp_test

import (
	"context"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/memory"
)

func TestHTTPVerificationStrictSharingSearchAndGetMany(t *testing.T) {
	env := newHTTPTestEnv(t, []string{httpAgentA, httpAgentB}, time.Minute)
	svc := memory.NewService(memory.Config{
		Store: env.db.Observations(),
		Verification: memory.VerificationConfig{
			Enabled: true, RequireForNewSharing: true,
			Reviewers: map[string][]string{"proj": {"reviewer-1"}},
		},
	})
	env.base.Memory = svc
	env.startServer([]string{httpAgentA, httpAgentB})
	clientA := env.connect(httpAgentA)
	clientB := env.connect(httpAgentB)

	tools, err := clientA.ListTools(context.Background(), nil)
	if err != nil || len(tools.Tools) != 9 {
		t.Fatalf("core tools=%d err=%v want 9", len(tools.Tools), err)
	}
	saved := mustHTTPToolJSON(t, clientA, "mnemos_save", map[string]any{
		"title": "HTTP verified inference", "content": "httpverifytoken inference body",
		"type": "pattern", "project": "proj", "importance": 7,
	})
	id, _ := saved["id"].(string)
	if id == "" {
		t.Fatalf("save returned no id: %v", saved)
	}
	// Strict mode: self-declared user+curated also stays private until approval.
	self := mustHTTPToolJSON(t, clientA, "mnemos_save", map[string]any{
		"title": "HTTP strict user", "content": "httpverifyusertoken body",
		"type": "convention", "project": "proj", "importance": 7,
		"source_kind": "user", "trust_tier": "curated",
	})
	selfID, _ := self["id"].(string)
	if selfID == "" {
		t.Fatalf("self save returned no id: %v", self)
	}

	checkSearch := func(query, wantID string, wantAgent, wantSource, wantStatus, wantVerifier string, wantPresent bool) map[string]any {
		t.Helper()
		out := mustHTTPToolJSON(t, clientB, "mnemos_search", map[string]any{"query": query, "project": "proj", "limit": 20})
		raw, _ := out["results"].([]any)
		for _, item := range raw {
			hit, _ := item.(map[string]any)
			if hit["id"] != wantID {
				continue
			}
			if !wantPresent {
				t.Fatalf("unapproved/revoked record leaked: %v", hit)
			}
			if hit["agent_id"] != wantAgent || hit["source_kind"] != wantSource ||
				hit["verification_status"] != wantStatus || hit["verified_by"] != wantVerifier {
				t.Fatalf("search verification metadata=%v", hit)
			}
			return hit
		}
		if wantPresent {
			t.Fatalf("expected hit %s missing from %v", wantID, out)
		}
		return nil
	}
	checkSearch("httpverifytoken", id, "", "", "", "", false)
	checkSearch("httpverifyusertoken", selfID, "", "", "", "", false)

	reviewCtx := access.WithFixedScope(context.Background(), "reviewer-1", "proj")
	approved, err := svc.VerifyObservation(reviewCtx, memory.VerifyInput{
		ObservationID: id, Project: "proj", ReviewerID: "reviewer-1",
		Decision: memory.VerificationApprove, Reason: "independent review",
		EventKey: "http-approve", ExpectedRevision: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	checkSearch("httpverifytoken", id, httpAgentA, "agent_inference", "approved", "reviewer-1", true)
	batch := mustHTTPToolJSON(t, clientB, "mnemos_get_many", map[string]any{
		"ids": []string{id}, "project": "proj",
	})
	items, _ := batch["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("get_many items=%v", batch)
	}
	item := items[0].(map[string]any)
	obs, _ := item["observation"].(map[string]any)
	if item["status"] != "ok" || item["agent_id"] != httpAgentA || item["source_kind"] != "agent_inference" ||
		item["verification_status"] != "approved" || item["verified_by"] != "reviewer-1" ||
		obs["verification_status"] != "approved" || obs["verified_by"] != "reviewer-1" ||
		obs["SourceKind"] != "agent_inference" {
		t.Fatalf("get_many verification fields=%v", item)
	}

	if _, err := svc.VerifyObservation(reviewCtx, memory.VerifyInput{
		ObservationID: selfID, Project: "proj", ReviewerID: "reviewer-1",
		Decision: memory.VerificationApprove, EventKey: "http-approve-user", ExpectedRevision: 0,
	}); err != nil {
		t.Fatal(err)
	}
	checkSearch("httpverifyusertoken", selfID, httpAgentA, "user", "approved", "reviewer-1", true)

	if _, err := svc.VerifyObservation(reviewCtx, memory.VerifyInput{
		ObservationID: id, Project: "proj", ReviewerID: "reviewer-1",
		Decision: memory.VerificationRevoke, Reason: "withdrawn", EventKey: "http-revoke",
		ExpectedRevision: approved.Event.Revision,
	}); err != nil {
		t.Fatal(err)
	}
	checkSearch("httpverifytoken", id, "", "", "", "", false)
	revokedBatch := mustHTTPToolJSON(t, clientB, "mnemos_get_many", map[string]any{
		"ids": []string{id}, "project": "proj",
	})
	if items, _ := revokedBatch["items"].([]any); len(items) != 1 || items[0].(map[string]any)["status"] != "unavailable" {
		t.Fatalf("revoked get_many=%v", revokedBatch)
	}
}
