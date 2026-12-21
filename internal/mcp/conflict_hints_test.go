package mcp_test

import (
	"encoding/json"
	"testing"
)

func TestMNemosSaveSurfacesConflictHintsWithoutInvalidating(t *testing.T) {
	h := newHarness(t)
	_, firstText := h.call("mnemos_save", map[string]any{
		"title": "auth policy", "content": "启用 JWT 鉴权", "type": "decision",
		"project": "proj", "topic_key": "auth", "source_kind": "user", "trust_tier": "curated",
	})
	var first map[string]any
	if err := json.Unmarshal([]byte(firstText), &first); err != nil {
		t.Fatal(err)
	}
	firstID, _ := first["id"].(string)
	if firstID == "" {
		t.Fatalf("first save lacked id: %s", firstText)
	}

	_, secondText := h.call("mnemos_save", map[string]any{
		"title": "auth policy reversal", "content": "禁用 JWT 鉴权", "type": "decision",
		"project": "proj", "topic_key": "auth",
	})
	var second map[string]any
	if err := json.Unmarshal([]byte(secondText), &second); err != nil {
		t.Fatal(err)
	}
	hints, _ := second["conflict_hints"].([]any)
	if len(hints) != 1 {
		t.Fatalf("conflict_hints=%v want 1 (%s)", second["conflict_hints"], secondText)
	}
	hint := hints[0].(map[string]any)
	if hint["id"] != firstID || hint["agent_id"] != "default" || hint["reason"] == "" {
		t.Fatalf("unexpected hint payload: %v", hint)
	}

	// The old record must remain live and searchable after the advisory hint.
	_, searchText := h.call("mnemos_search", map[string]any{"query": "启用 JWT 鉴权", "project": "proj"})
	var search map[string]any
	if err := json.Unmarshal([]byte(searchText), &search); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, raw := range search["results"].([]any) {
		if raw.(map[string]any)["id"] == firstID {
			found = true
		}
	}
	if !found {
		t.Fatalf("conflict hint invalidated or hid the old record: %s", searchText)
	}
}
