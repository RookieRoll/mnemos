package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestFixedAgentConflictMiddlewareResultType(t *testing.T) {
	s := &Server{cfg: Config{FixedAgentID: "agent-fixed"}}
	nextCalled := false
	next := func(context.Context, string, mcpsdk.Request) (mcpsdk.Result, error) {
		nextCalled = true
		return &mcpsdk.CallToolResult{}, nil
	}
	handler := s.fixedAgentRequestMiddleware(next)
	modernMeta := mcpsdk.Meta{mcpsdk.MetaKeyProtocolVersion: "2026-07-28"}

	cases := []struct {
		name       string
		args       map[string]any
		meta       mcpsdk.Meta
		continuity bool
	}{
		{
			name: "modern direct conflict",
			args: map[string]any{"title": "T", "agent_id": "other"},
			meta: modernMeta,
		},
		{
			name:       "modern continuity conflict",
			args:       map[string]any{"continuity": map[string]any{"agent_id": "other"}},
			meta:       modernMeta,
			continuity: true,
		},
		{
			name: "legacy conflict",
			args: map[string]any{"title": "T", "agent_id": "other"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			nextCalled = false
			rawArgs, err := json.Marshal(tc.args)
			if err != nil {
				t.Fatal(err)
			}
			name := "mnemos_save"
			if tc.continuity {
				name = "mnemos_checkpoint"
			}
			req := &mcpsdk.CallToolRequest{Params: &mcpsdk.CallToolParamsRaw{Name: name, Arguments: rawArgs, Meta: tc.meta}}
			result, err := handler(context.Background(), "tools/call", req)
			if err != nil {
				t.Fatalf("middleware err=%v", err)
			}
			if nextCalled {
				t.Fatal("conflict reached the tool handler")
			}
			wire, err := json.Marshal(result)
			if err != nil {
				t.Fatalf("marshal result: %v", err)
			}
			var decoded map[string]any
			if err := json.Unmarshal(wire, &decoded); err != nil {
				t.Fatalf("decode result: %v", err)
			}
			if decoded["isError"] != true {
				t.Fatalf("isError=%v wire=%s", decoded["isError"], wire)
			}
			if tc.meta != nil {
				if decoded["resultType"] != "complete" {
					t.Fatalf("modern resultType=%v wire=%s", decoded["resultType"], wire)
				}
			} else if _, present := decoded["resultType"]; present {
				t.Fatalf("legacy result unexpectedly has resultType: %s", wire)
			}
			text, _ := json.Marshal(decoded["content"])
			if !strings.Contains(string(text), "fixed agent_id conflict") {
				t.Fatalf("conflict text missing from wire: %s", wire)
			}
			var clientResult mcpsdk.CallToolResult
			if err := json.Unmarshal(wire, &clientResult); err != nil {
				t.Fatalf("client unmarshal result: %v wire=%s", err, wire)
			}
			if !clientResult.IsError || len(clientResult.Content) == 0 {
				t.Fatalf("client result isError=%v content=%v", clientResult.IsError, clientResult.Content)
			}
			if tc.continuity {
				body, ok := decoded["structuredContent"].(map[string]any)
				if !ok || body["code"] != "conflict" || body["error"] != "fixed agent_id conflict" {
					t.Fatalf("continuity conflict body=%v wire=%s", decoded["structuredContent"], wire)
				}
			}
		})
	}
}
