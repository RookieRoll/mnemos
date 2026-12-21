package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/continuity"
	"github.com/polyxmedia/mnemos/internal/continuityflow"
	"github.com/polyxmedia/mnemos/internal/mcp"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/prewarm"
)

type emptyCueComposer struct{}

func (emptyCueComposer) Build(context.Context, prewarm.Request) (*prewarm.Block, error) {
	return &prewarm.Block{}, nil
}

func newManagedCueServer(env *atomicEnv, composer continuityflow.Composer, recall, inject bool, withCues bool) *mcp.Server {
	provider := func(_ context.Context, id string) (access.Policy, bool, error) {
		p := envPolicy(env, id)
		p.Recall = recall
		p.Inject = inject
		return p, true, nil
	}
	flow := continuityflow.New(continuityflow.Config{
		Core:           continuity.New(continuity.Config{Store: env.db.Continuity()}),
		LegacySessions: env.sessions, Composer: composer,
	})
	cfg := mcp.Config{
		Flow: flow, Memory: env.mem, Sessions: env.sessions, Skills: env.skl,
		Touches: env.db.Touches(), Prewarm: env.pw, DefaultProject: env.project,
		Access: env.db.Access(), HostPolicy: provider,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if withCues {
		cfg.Cues = memory.NewCueService(memory.CueConfig{Store: env.db.Cues()})
	}
	return mcp.NewServer(cfg)
}

func TestManagedSessionStartCuesHonorRecallAndInjectAndDegradeOnCueFailure(t *testing.T) {
	for _, tc := range []struct {
		name       string
		continuity bool
		recall     bool
		inject     bool
		withCues   bool
		wantCue    bool
	}{
		{"continuity allowed", true, true, true, true, true},
		{"legacy allowed", false, true, true, true, true},
		{"continuity recall denied", true, false, true, true, false},
		{"legacy recall denied", false, false, true, true, false},
		{"continuity inject denied", true, true, false, true, false},
		{"legacy inject denied", false, true, false, true, false},
		{"continuity cue lookup failure degrades", true, true, true, false, false},
		{"legacy cue lookup failure degrades", false, true, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			env := newAtomicEnv(t)
			if _, err := env.mem.Save(ctx, memory.SaveInput{
				AgentID: env.subject, Project: env.project, Title: "CUE_TITLE_SECRET",
				Content: "CUE_SECRET_BODY_9f3a should not leak", Type: memory.TypeConvention,
				Importance: 8, Cues: []string{"cmd:git commit"},
			}); err != nil {
				t.Fatal(err)
			}
			srv := newManagedCueServer(env, emptyCueComposer{}, tc.recall, tc.inject, tc.withCues)
			cs, ss := dialAtomic(t, ctx, srv)
			defer cs.Close()
			defer ss.Close()
			var args map[string]any
			if tc.continuity {
				args = contArgs(env, "managed-cue-"+strings.ReplaceAll(tc.name, " ", "-"), env.root, env.project, "cue permission")
			} else {
				args = legacyArgs(env.project, "cue permission")
			}
			args["action_context"] = map[string]any{"command": "git commit -m managed"}
			out, text, failed := atomicStart(t, ctx, cs, args)
			if failed || out.SessionID == "" {
				t.Fatalf("session receipt must survive cue downgrade/permission denial: failed=%v text=%s", failed, text)
			}
			var raw map[string]any
			if err := json.Unmarshal([]byte(text), &raw); err != nil {
				t.Fatalf("non-JSON response %q: %v", text, err)
			}
			cues, _ := raw["cues"].([]any)
			if !tc.wantCue && strings.Contains(text, "CUE_SECRET_BODY_9f3a") {
				t.Fatalf("cue body leaked while recall=%v inject=%v withCues=%v: %s", tc.recall, tc.inject, tc.withCues, text)
			}
			if tc.wantCue {
				if len(cues) != 1 {
					t.Fatalf("allowed managed cue missing: %s", text)
				}
			} else if len(cues) != 0 {
				t.Fatalf("denied/failed cue returned %d notices: %s", len(cues), text)
			}
		})
	}
}
