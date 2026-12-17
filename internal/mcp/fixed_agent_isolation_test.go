package mcp_test

import (
	"context"
	"strings"
	"testing"

	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/skills"
)

func seedFixedObs(t *testing.T, mem *memory.Service, ctx context.Context, agent, project, title, content string, pinned bool) *memory.Observation {
	t.Helper()
	res, err := mem.Save(ctx, memory.SaveInput{
		Title: title, Content: content, Type: memory.TypePattern,
		AgentID: agent, Project: project, Importance: 7, Pinned: pinned,
	})
	if err != nil {
		t.Fatal(err)
	}
	return res.Observation
}

func assertNoMarkers(t *testing.T, label, text string, markers ...string) {
	t.Helper()
	for _, marker := range markers {
		if strings.Contains(text, marker) {
			t.Fatalf("%s leaked marker %q: %s", label, marker, text)
		}
	}
}

func TestFixedAgentSkillPrewarmAndSameNameIsolation(t *testing.T) {
	env := newFixedEnv(t, "agent-fixed", "proj", false)

	res, text := env.call("mnemos_session_start", map[string]any{"goal": "deploy"})
	if res.IsError {
		t.Fatal(text)
	}
	sidP := jsonMap(t, text)["session_id"].(string)

	res, text = env.call("mnemos_skill_save", map[string]any{
		"name": "deploy-skill", "description": "P_SKILL_SECRET", "procedure": "1. deploy steps",
	})
	if res.IsError {
		t.Fatal(text)
	}
	pSkillID := jsonMap(t, text)["id"].(string)
	if jsonMap(t, text)["version"] != float64(1) {
		t.Fatalf("P skill version=%v", jsonMap(t, text)["version"])
	}
	_, matchP := env.call("mnemos_skill_match", map[string]any{"query": "deploy"})
	if !strings.Contains(matchP, "P_SKILL_SECRET") || !strings.Contains(matchP, pSkillID) {
		t.Fatalf("P skill_match missing own skill: %s", matchP)
	}
	res, pmP := env.call("mnemos_premortem", map[string]any{"plan": "deploy"})
	if res.IsError || !strings.Contains(pmP, "P_SKILL_SECRET") {
		t.Fatalf("P premortem missing own skill: %s", pmP)
	}
	res, text = env.call("mnemos_skill_save", map[string]any{
		"name": "deploy-skill", "description": "P_UPDATED", "procedure": "2. deploy steps",
	})
	if res.IsError || jsonMap(t, text)["version"] != float64(2) {
		t.Fatalf("P same-project update failed: %s", text)
	}
	res, text = env.call("mnemos_session_end", map[string]any{"session_id": sidP, "summary": "p done"})
	if res.IsError {
		t.Fatal(text)
	}

	res, text = env.call("mnemos_session_start", map[string]any{"project": "other", "goal": "deploy"})
	if res.IsError {
		t.Fatal(text)
	}
	sidQ := jsonMap(t, text)["session_id"].(string)
	assertNoMarkers(t, "Q session_start", text, "P_SKILL_SECRET", "P_UPDATED", "deploy-skill", pSkillID)
	_, matchQ := env.call("mnemos_skill_match", map[string]any{"query": "deploy"})
	assertNoMarkers(t, "Q skill_match", matchQ, "P_SKILL_SECRET", "P_UPDATED", "deploy-skill", pSkillID)
	res, pmQ := env.call("mnemos_premortem", map[string]any{"plan": "deploy", "project": "other"})
	if res.IsError {
		t.Fatal(pmQ)
	}
	assertNoMarkers(t, "Q premortem", pmQ, "P_SKILL_SECRET", "P_UPDATED", "deploy-skill", pSkillID)

	res, saveQ := env.call("mnemos_skill_save", map[string]any{
		"name": "deploy-skill", "description": "Q_OVERWRITE", "procedure": "q overwrite",
	})
	if !res.IsError {
		t.Fatalf("Q same-name cross-project overwrite accepted: %s", saveQ)
	}

	res, text = env.call("mnemos_skill_save", map[string]any{
		"name": "q-deploy", "description": "Q_SKILL_SECRET", "procedure": "1. q deploy",
	})
	if res.IsError || jsonMap(t, text)["version"] != float64(1) {
		t.Fatalf("Q own skill save: %s", text)
	}
	qSkillID := jsonMap(t, text)["id"].(string)
	res, text = env.call("mnemos_skill_save", map[string]any{
		"name": "q-deploy", "description": "Q_SKILL_UPDATED", "procedure": "2. q deploy",
	})
	if res.IsError || jsonMap(t, text)["version"] != float64(2) {
		t.Fatalf("Q same-project update: %s", text)
	}
	_, matchQ = env.call("mnemos_skill_match", map[string]any{"query": "deploy"})
	if !strings.Contains(matchQ, "Q_SKILL_UPDATED") || !strings.Contains(matchQ, qSkillID) {
		t.Fatalf("Q skill_match missing own skill: %s", matchQ)
	}
	assertNoMarkers(t, "Q skill_match after own save", matchQ, "P_SKILL_SECRET", "P_UPDATED", "deploy-skill", pSkillID)
	res, pmQ = env.call("mnemos_premortem", map[string]any{"plan": "deploy", "project": "other"})
	if res.IsError || !strings.Contains(pmQ, "Q_SKILL_UPDATED") {
		t.Fatalf("Q premortem missing own skill: %s", pmQ)
	}
	assertNoMarkers(t, "Q premortem after own save", pmQ, "P_SKILL_SECRET", "P_UPDATED", "deploy-skill", pSkillID)
	res, text = env.call("mnemos_session_end", map[string]any{"session_id": sidQ, "summary": "q done"})
	if res.IsError {
		t.Fatal(text)
	}

	res, text = env.call("mnemos_session_start", map[string]any{"goal": "deploy"})
	if res.IsError {
		t.Fatal(text)
	}
	if !strings.Contains(text, "P_UPDATED") {
		t.Fatalf("P session_start missing updated skill: %s", text)
	}
	assertNoMarkers(t, "P session_start", text, "Q_SKILL_SECRET", "Q_SKILL_UPDATED", "q-deploy", qSkillID)
	_, matchP = env.call("mnemos_skill_match", map[string]any{"query": "deploy"})
	assertNoMarkers(t, "P skill_match after Q", matchP, "Q_SKILL_SECRET", "Q_SKILL_UPDATED", "q-deploy", qSkillID)
	if matches, ok := jsonMap(t, matchP)["matches"].([]any); !ok || len(matches) != 1 {
		t.Fatalf("P match should keep only P skill: %s", matchP)
	} else if row := matches[0].(map[string]any); row["id"] != pSkillID || row["version"] != float64(2) {
		t.Fatalf("P skill changed after Q attempt: %v", row)
	}
}

func TestFixedAgentUnattributedAndGlobalPinIsolation(t *testing.T) {
	env := newFixedEnv(t, "agent-fixed", "proj", false)
	bg := context.Background()
	empty := seedFixedObs(t, env.mem, bg, "agent-fixed", "", "EMPTY_SECRET_TITLE", "EMPTY_BODY_SECRET", false)
	foreign := seedFixedObs(t, env.mem, bg, "agent-fixed", "other", "FOREIGN_SECRET_TITLE", "FOREIGN_BODY_SECRET", false)
	ownP := seedFixedObs(t, env.mem, bg, "agent-fixed", "proj", "OWN_P_TITLE", "OWN_P_BODY", false)
	globalPin := seedFixedObs(t, env.mem, bg, "agent-fixed", "", "GLOBAL_PIN_TITLE", "GLOBAL_PIN_BODY", true)
	pPin := seedFixedObs(t, env.mem, bg, "agent-fixed", "proj", "PIN_P_TITLE", "PIN_P_BODY", true)
	qPin := seedFixedObs(t, env.mem, bg, "agent-fixed", "other", "PIN_Q_TITLE", "PIN_Q_BODY", true)
	untagged, err := env.db.Skills().Upsert(bg, skills.SaveInput{
		AgentID: "agent-fixed", Name: "untagged-skill",
		Description: "UNTAGGED_SKILL_SECRET deploy", Procedure: "1. hidden deploy",
	})
	if err != nil {
		t.Fatal(err)
	}
	if rawMatches, err := env.db.Skills().Match(bg, skills.MatchInput{Query: "hidden", AgentID: "agent-fixed"}); err != nil || len(rawMatches) == 0 {
		t.Fatalf("seed untagged skill not matchable: %+v err=%v", rawMatches, err)
	}

	res, text := env.call("mnemos_session_start", map[string]any{"goal": "nomatch"})
	if res.IsError {
		t.Fatal(text)
	}
	if !strings.Contains(text, "GLOBAL_PIN_TITLE") || !strings.Contains(text, "PIN_P_TITLE") {
		t.Fatalf("P prewarm missing expected pins: %s", text)
	}
	assertNoMarkers(t, "P session_start", text, "PIN_Q_TITLE", "PIN_Q_BODY")
	sidP := jsonMap(t, text)["session_id"].(string)

	for _, tc := range []struct {
		id     string
		secret string
	}{
		{empty.ID, "EMPTY_BODY_SECRET"},
		{foreign.ID, "FOREIGN_BODY_SECRET"},
		{globalPin.ID, "GLOBAL_PIN_BODY"},
	} {
		res, got := env.call("mnemos_get", map[string]any{"id": tc.id})
		if !res.IsError {
			t.Fatalf("P get accepted unattributed/foreign row %s: %s", tc.id, got)
		}
		assertNoMarkers(t, "P get rejection", got, tc.secret)
		res, got = env.call("mnemos_delete", map[string]any{"id": tc.id})
		if !res.IsError {
			t.Fatalf("P delete accepted unattributed/foreign row %s: %s", tc.id, got)
		}
		assertNoMarkers(t, "P delete rejection", got, tc.secret)
		if row, err := env.mem.Get(bg, tc.id); err != nil {
			t.Fatalf("rejected delete removed %s: %v", tc.id, err)
		} else if row.Title == "" {
			t.Fatalf("row %s corrupted", tc.id)
		}
	}

	res, got := env.call("mnemos_pin", map[string]any{"id": globalPin.ID, "pinned": false})
	if !res.IsError {
		t.Fatalf("P unpin global accepted: %s", got)
	}
	res, got = env.call("mnemos_pin", map[string]any{"id": qPin.ID, "pinned": false})
	if !res.IsError {
		t.Fatalf("P unpin Q pin accepted: %s", got)
	}
	for _, id := range []string{globalPin.ID, qPin.ID} {
		row, err := env.mem.Get(bg, id)
		if err != nil || !row.Pinned {
			t.Fatalf("rejected unpin changed %s: %+v err=%v", id, row, err)
		}
	}
	res, got = env.call("mnemos_pin", map[string]any{"id": pPin.ID, "pinned": false})
	if res.IsError {
		t.Fatalf("P unpin own pin rejected: %s", got)
	}
	if row, err := env.mem.Get(bg, pPin.ID); err != nil || row.Pinned {
		t.Fatalf("own unpin not stored: %+v err=%v", row, err)
	}
	res, got = env.call("mnemos_pin", map[string]any{"id": ownP.ID, "pinned": true})
	if res.IsError {
		t.Fatalf("P pin own row rejected: %s", got)
	}
	res, got = env.call("mnemos_get", map[string]any{"id": ownP.ID})
	if res.IsError || !strings.Contains(got, "OWN_P_BODY") {
		t.Fatalf("P own positive get: %s", got)
	}

	_, matchText := env.call("mnemos_skill_match", map[string]any{"query": "hidden"})
	assertNoMarkers(t, "P skill_match untagged", matchText, "UNTAGGED_SKILL_SECRET", untagged.ID)
	res, got = env.call("mnemos_skill_score", map[string]any{"id": untagged.ID})
	if !res.IsError {
		t.Fatalf("P skill_score untagged accepted: %s", got)
	}
	res, got = env.call("mnemos_skill_save", map[string]any{
		"name": "untagged-skill", "description": "OVERWRITE", "procedure": "overwrite",
	})
	if !res.IsError {
		t.Fatalf("P same-name untagged save accepted: %s", got)
	}
	rowSk, err := env.db.Skills().Get(bg, untagged.ID)
	if err != nil || rowSk.Description != "UNTAGGED_SKILL_SECRET deploy" || rowSk.Version != 1 {
		t.Fatalf("untagged skill changed: %+v err=%v", rowSk, err)
	}
	res, text = env.call("mnemos_session_end", map[string]any{"session_id": sidP, "summary": "p done"})
	if res.IsError {
		t.Fatal(text)
	}

	res, text = env.call("mnemos_session_start", map[string]any{"project": "other", "goal": "nomatch"})
	if res.IsError {
		t.Fatal(text)
	}
	if !strings.Contains(text, "GLOBAL_PIN_TITLE") || !strings.Contains(text, "PIN_Q_TITLE") {
		t.Fatalf("Q prewarm missing expected pins: %s", text)
	}
	assertNoMarkers(t, "Q session_start", text, "OWN_P_TITLE", "PIN_P_TITLE", "EMPTY_BODY_SECRET")
	for _, tc := range []struct {
		id     string
		secret string
	}{
		{empty.ID, "EMPTY_BODY_SECRET"},
		{ownP.ID, "OWN_P_BODY"},
		{globalPin.ID, "GLOBAL_PIN_BODY"},
	} {
		res, got := env.call("mnemos_get", map[string]any{"id": tc.id})
		if !res.IsError {
			t.Fatalf("Q get accepted unattributed/foreign row %s: %s", tc.id, got)
		}
		assertNoMarkers(t, "Q get rejection", got, tc.secret)
	}
	res, got = env.call("mnemos_get", map[string]any{"id": qPin.ID})
	if res.IsError || !strings.Contains(got, "PIN_Q_BODY") {
		t.Fatalf("Q own positive get: %s", got)
	}
	res, got = env.call("mnemos_pin", map[string]any{"id": globalPin.ID, "pinned": false})
	if !res.IsError {
		t.Fatalf("Q unpin global accepted: %s", got)
	}
	res, got = env.call("mnemos_pin", map[string]any{"id": qPin.ID, "pinned": false})
	if res.IsError {
		t.Fatalf("Q unpin own rejected: %s", got)
	}
	rowGlobal, err := env.mem.Get(bg, globalPin.ID)
	if err != nil || !rowGlobal.Pinned {
		t.Fatalf("global pin modified after rejected unpin: %+v err=%v", rowGlobal, err)
	}
	res, got = env.call("mnemos_skill_save", map[string]any{
		"name": "untagged-skill", "description": "Q_OVERWRITE", "procedure": "q overwrite",
	})
	if !res.IsError {
		t.Fatalf("Q same-name untagged save accepted: %s", got)
	}
}

func TestFixedAgentUnsetPreservesSkillAndAttributionLegacy(t *testing.T) {
	env := newFixedEnv(t, "", "proj", false)
	bg := context.Background()
	empty := seedFixedObs(t, env.mem, bg, "agent-fixed", "", "LEGACY_EMPTY_TITLE", "LEGACY_EMPTY_BODY", false)
	res, text := env.call("mnemos_get", map[string]any{"id": empty.ID})
	if res.IsError || !strings.Contains(text, "LEGACY_EMPTY_BODY") {
		t.Fatalf("legacy empty-project get: %s", text)
	}
	res, text = env.call("mnemos_skill_save", map[string]any{
		"name": "legacy-skill", "description": "LEGACY_V1", "procedure": "1. step",
		"tags": []string{"project:proj"},
	})
	if res.IsError {
		t.Fatal(text)
	}
	res, text = env.call("mnemos_skill_save", map[string]any{
		"name": "legacy-skill", "description": "LEGACY_V2", "procedure": "2. step",
		"tags": []string{"project:other"},
	})
	if res.IsError || jsonMap(t, text)["version"] != float64(2) {
		t.Fatalf("legacy same-name update across projects: %s", text)
	}
	untagged, err := env.db.Skills().Upsert(bg, skills.SaveInput{
		AgentID: "agent-fixed", Name: "legacy-untagged",
		Description: "LEGACY_UNTAGGED_SECRET", Procedure: "1. step",
	})
	if err != nil {
		t.Fatal(err)
	}
	res, text = env.call("mnemos_skill_score", map[string]any{"id": untagged.ID})
	if res.IsError || jsonMap(t, text)["skill_id"] != untagged.ID {
		t.Fatalf("legacy untagged skill_score: %s", text)
	}
	_, matchText := env.call("mnemos_skill_match", map[string]any{"query": "step"})
	if !strings.Contains(matchText, "LEGACY_V2") || !strings.Contains(matchText, "LEGACY_UNTAGGED_SECRET") {
		t.Fatalf("legacy skill_match: %s", matchText)
	}
}
