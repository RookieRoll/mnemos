package mcp_test

import (
	"context"
	"strings"
	"testing"

	"github.com/polyxmedia/mnemos/internal/memory"
)

func TestFixedAgentRecoveryAndPremortemStayScoped(t *testing.T) {
	env := newFixedEnv(t, "agent-fixed", "proj", false)
	ctx := context.Background()
	res, text := env.call("mnemos_session_start", map[string]any{"goal": "recovery"})
	if res.IsError {
		t.Fatal(text)
	}
	sessID := jsonMap(t, text)["session_id"].(string)
	save := func(agent, project, title, content string) string {
		t.Helper()
		out, err := env.mem.Save(ctx, memory.SaveInput{
			Title: title, Content: content, Type: memory.TypeCorrection,
			AgentID: agent, Project: project, SessionID: sessID, Importance: 7,
		})
		if err != nil {
			t.Fatal(err)
		}
		return out.Observation.ID
	}
	ownID := save("agent-fixed", "proj", "own deploy fix", "deploy own body")
	foreignAgent := save("other", "proj", "FOREIGN_AGENT_SECRET", "deploy FOREIGN_AGENT_SECRET")
	foreignProject := save("agent-fixed", "other", "FOREIGN_PROJECT_SECRET", "deploy FOREIGN_PROJECT_SECRET")
	if ownID == "" || foreignAgent == "" || foreignProject == "" {
		t.Fatal("missing seeded IDs")
	}

	res, text = env.call("mnemos_context", map[string]any{"mode": "recovery", "session_id": sessID})
	if res.IsError {
		t.Fatal(text)
	}
	if !strings.Contains(text, "own deploy fix") || strings.Contains(text, "SECRET") {
		t.Fatalf("recovery scoping wrong: %s", text)
	}
	res, text = env.call("mnemos_context", map[string]any{"mode": "recovery", "session_id": sessID, "project": "other"})
	if !res.IsError {
		t.Fatalf("cross-project recovery accepted: %s", text)
	}
	res, text = env.call("mnemos_context", map[string]any{"mode": "recovery", "session_id": sessID, "agent_id": "other"})
	if !res.IsError || !strings.Contains(text, "fixed agent_id conflict") {
		t.Fatalf("conflict recovery res.IsError=%v text=%s", res.IsError, text)
	}

	res, text = env.call("mnemos_premortem", map[string]any{"plan": "deploy"})
	if res.IsError {
		t.Fatal(text)
	}
	if !strings.Contains(text, "own deploy fix") || strings.Contains(text, "SECRET") {
		t.Fatalf("premortem scoping wrong: %s", text)
	}
	res, text = env.call("mnemos_premortem", map[string]any{"plan": "deploy", "project": "other"})
	if res.IsError {
		t.Fatal(text)
	}
	if strings.Contains(text, "FOREIGN_AGENT_SECRET") || !strings.Contains(text, "FOREIGN_PROJECT_SECRET") || strings.Contains(text, "own deploy fix") {
		t.Fatalf("explicit other-project premortem scope wrong: %s", text)
	}
	res, text = env.call("mnemos_premortem", map[string]any{"plan": "deploy", "agent_id": "other"})
	if !res.IsError || !strings.Contains(text, "fixed agent_id conflict") {
		t.Fatalf("conflict premortem res.IsError=%v text=%s", res.IsError, text)
	}
}

func TestFixedAgentRejectsUnresolvableProject(t *testing.T) {
	env := newFixedEnv(t, "agent-fixed", "", false)
	if res, text := env.call("mnemos_save", map[string]any{"title": "no project", "content": "x", "type": "pattern"}); !res.IsError {
		t.Fatalf("save without determinable project accepted: %s", text)
	}
	if res, text := env.call("mnemos_search", map[string]any{"query": "x"}); !res.IsError {
		t.Fatalf("search without determinable project accepted: %s", text)
	}
	if res, text := env.call("mnemos_get", map[string]any{"id": "missing"}); !res.IsError {
		t.Fatalf("get without determinable project accepted: %s", text)
	}
	if res, text := env.call("mnemos_session_start", map[string]any{"goal": "g"}); !res.IsError {
		t.Fatalf("session_start without determinable project accepted: %s", text)
	}
	id, err := env.mem.Save(context.Background(), memory.SaveInput{
		Title: "explicit", Content: "explicit body", Type: memory.TypePattern, AgentID: "agent-fixed", Project: "proj",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res, text := env.call("mnemos_save", map[string]any{"title": "explicit ok", "content": "explicit body 2", "type": "pattern", "project": "proj"}); res.IsError {
		t.Fatalf("explicit project save rejected: %s", text)
	}
	res, text := env.call("mnemos_get_many", map[string]any{"project": "proj", "ids": []string{id.Observation.ID}})
	if res.IsError || !strings.Contains(text, "explicit") || !strings.Contains(text, "\"status\": \"ok\"") {
		// get_many remains usable when the request carries its explicit project.
		t.Fatalf("explicit project get_many: %s", text)
	}
}
