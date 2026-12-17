package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/continuity"
	"github.com/polyxmedia/mnemos/internal/continuityflow"
	"github.com/polyxmedia/mnemos/internal/mcp"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/prewarm"
	"github.com/polyxmedia/mnemos/internal/session"
	"github.com/polyxmedia/mnemos/internal/skills"
	"github.com/polyxmedia/mnemos/internal/storage"
)

type atomicEnv struct {
	ctx                    context.Context
	db                     *storage.DB
	root, otherRoot        string
	workspaceKey, otherKey string
	subject, project       string
	mem                    *memory.Service
	sessions               *session.Service
	skl                    *skills.Service
	pw                     *prewarm.Service
}

func newAtomicEnv(t *testing.T) *atomicEnv {
	t.Helper()
	ctx := context.Background()
	db, err := storage.Open(ctx, t.TempDir()+"/atomic.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	root, otherRoot := t.TempDir(), t.TempDir()
	w, err := (continuity.LocalResolver{}).Resolve(ctx, root, root)
	if err != nil {
		t.Fatal(err)
	}
	other, err := (continuity.LocalResolver{}).Resolve(ctx, otherRoot, otherRoot)
	if err != nil {
		t.Fatal(err)
	}
	return &atomicEnv{
		ctx: ctx, db: db, root: root, otherRoot: otherRoot,
		workspaceKey: w.Key, otherKey: other.Key, subject: "default", project: "atomic-project",
		mem:      memory.NewService(memory.Config{Store: db.Observations()}),
		sessions: session.NewService(session.Config{Store: db.Sessions()}),
		skl:      skills.NewService(skills.Config{Store: db.Skills()}),
		pw:       prewarm.NewService(prewarm.Config{Observations: db.Observations(), Sessions: db.Sessions(), Skills: db.Skills(), Touches: db.Touches()}),
	}
}

type atomicPolicyFunc func(context.Context, string) (access.Policy, bool, error)

func envPolicy(env *atomicEnv, sessionID string) access.Policy {
	return access.Policy{
		Identity: access.Identity{HostID: "synthetic-host", SubjectID: env.subject, ProjectID: env.project, WorkspaceID: env.workspaceKey, HostInstance: "synthetic-instance", SessionID: sessionID},
		Mode:     access.ReadWrite, WriterID: env.subject, Recall: true, Inject: true, Capture: true, Touch: true,
	}
}

func envProvider(env *atomicEnv) func(context.Context, string) (access.Policy, bool, error) {
	return func(_ context.Context, id string) (access.Policy, bool, error) { return envPolicy(env, id), true, nil }
}

type failingAtomicComposer struct{}

func (failingAtomicComposer) Build(context.Context, prewarm.Request) (*prewarm.Block, error) {
	return nil, errors.New("synthetic non-authorization prewarm failure")
}

type atomicRepo struct {
	base access.Repository
	mu   sync.Mutex
	n    int
	on   func(n int, sessionID string) error
}

func (r *atomicRepo) calls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.n
}

func (r *atomicRepo) Policy(ctx context.Context, sessionID string) (access.Policy, error) {
	r.mu.Lock()
	r.n++
	n := r.n
	r.mu.Unlock()
	if r.on != nil {
		if err := r.on(n, sessionID); err != nil {
			return access.Policy{}, err
		}
	}
	return r.base.Policy(ctx, sessionID)
}

func (r *atomicRepo) SavePolicy(ctx context.Context, p access.Policy) error {
	return r.base.SavePolicy(ctx, p)
}

func (r *atomicRepo) RevokePolicy(ctx context.Context, sessionID string) error {
	rev, ok := r.base.(access.Revoker)
	if !ok {
		return errors.New("synthetic base repository is not a revoker")
	}
	return rev.RevokePolicy(ctx, sessionID)
}

type atomicServerOpts struct {
	managed    bool
	repo       access.Repository
	hostPolicy func(context.Context, string) (access.Policy, bool, error)
	composer   continuityflow.Composer
}

func newAtomicServer(t *testing.T, env *atomicEnv, opts atomicServerOpts) *mcp.Server {
	t.Helper()
	composer := opts.composer
	if composer == nil {
		composer = env.pw
	}
	flow := continuityflow.New(continuityflow.Config{
		Core:           continuity.New(continuity.Config{Store: env.db.Continuity()}),
		LegacySessions: env.sessions, Composer: composer,
	})
	cfg := mcp.Config{
		Flow: flow, Memory: env.mem, Sessions: env.sessions, Skills: env.skl,
		Touches: env.db.Touches(), Prewarm: env.pw, DefaultProject: env.project,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if opts.managed {
		cfg.Access = opts.repo
		if cfg.Access == nil {
			cfg.Access = env.db.Access()
		}
		cfg.HostPolicy = opts.hostPolicy
	}
	return mcp.NewServer(cfg)
}

func dialAtomic(t *testing.T, ctx context.Context, srv *mcp.Server) (*mcpsdk.ClientSession, *mcpsdk.ServerSession) {
	t.Helper()
	left, right := mcpsdk.NewInMemoryTransports()
	ss, err := srv.SDK().Connect(ctx, left, nil)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "atomic-test", Version: "1"}, nil).Connect(ctx, right, nil)
	if err != nil {
		t.Fatal(err)
	}
	return cs, ss
}

type atomicStartOut struct {
	SessionID     string `json:"session_id"`
	Status        string `json:"status"`
	ContextStatus string `json:"context_status"`
	Prewarm       string `json:"prewarm"`
}

func atomicStart(t *testing.T, ctx context.Context, cs *mcpsdk.ClientSession, args map[string]any) (atomicStartOut, string, bool) {
	t.Helper()
	res, err := cs.CallTool(ctx, &mcpsdk.CallToolParams{Name: "mnemos_session_start", Arguments: args})
	if err != nil {
		return atomicStartOut{}, err.Error(), true
	}
	text := ""
	if len(res.Content) > 0 {
		if tc, ok := res.Content[0].(*mcpsdk.TextContent); ok {
			text = tc.Text
		}
	}
	if res.IsError {
		return atomicStartOut{}, text, true
	}
	var out atomicStartOut
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("session_start non-JSON response %q: %v", text, err)
	}
	return out, text, false
}

func contArgs(env *atomicEnv, key, root, project, goal string) map[string]any {
	return map[string]any{
		"goal": goal, "agent_id": env.subject, "project": project,
		"continuity": map[string]any{
			"protocol_version": 1, "start_key": key, "harness_kind": "pi",
			"cwd": root, "workspace_root": root, "agent_id": env.subject, "project": project, "goal": goal,
		},
	}
}

func legacyArgs(project, goal string) map[string]any {
	return map[string]any{"goal": goal, "project": project}
}

func atomicCounts(t *testing.T, ctx context.Context, db *storage.DB) (sessions, bindings, policies int) {
	t.Helper()
	for q, dst := range map[string]*int{
		`SELECT COUNT(*) FROM sessions`:                    &sessions,
		`SELECT COUNT(*) FROM session_continuity_bindings`: &bindings,
		`SELECT COUNT(*) FROM session_access_policies`:     &policies,
	} {
		if err := db.SQL().QueryRowContext(ctx, q).Scan(dst); err != nil {
			t.Fatal(err)
		}
	}
	return
}

func TestManagedStartRejectsWithoutRows(t *testing.T) {
	ctx := context.Background()
	provider := envProvider
	cases := []struct {
		name       string
		managed    bool
		branch     string
		hostPolicy func(*atomicEnv) func(context.Context, string) (access.Policy, bool, error)
		args       func(*atomicEnv) map[string]any
	}{
		{"continuity missing binding", true, "continuity", func(*atomicEnv) func(context.Context, string) (access.Policy, bool, error) { return nil }, func(env *atomicEnv) map[string]any {
			return contArgs(env, "missing-binding", env.root, env.project, "goal")
		}},
		{"legacy missing binding", true, "legacy", func(*atomicEnv) func(context.Context, string) (access.Policy, bool, error) { return nil }, func(env *atomicEnv) map[string]any {
			return legacyArgs(env.project, "goal")
		}},
		{"continuity agent conflict", true, "continuity", func(env *atomicEnv) func(context.Context, string) (access.Policy, bool, error) { return provider(env) }, func(env *atomicEnv) map[string]any {
			a := contArgs(env, "bad-agent", env.root, env.project, "goal")
			a["agent_id"] = "spoofed"
			a["continuity"].(map[string]any)["agent_id"] = "spoofed"
			return a
		}},
		{"continuity project conflict", true, "continuity", func(env *atomicEnv) func(context.Context, string) (access.Policy, bool, error) { return provider(env) }, func(env *atomicEnv) map[string]any {
			return contArgs(env, "bad-project", env.root, "other-project", "goal")
		}},
		{"continuity root conflict", true, "continuity", func(env *atomicEnv) func(context.Context, string) (access.Policy, bool, error) { return provider(env) }, func(env *atomicEnv) map[string]any {
			return contArgs(env, "bad-root", env.otherRoot, env.project, "goal")
		}},
		{"legacy agent conflict", true, "legacy", func(env *atomicEnv) func(context.Context, string) (access.Policy, bool, error) { return provider(env) }, func(env *atomicEnv) map[string]any {
			a := legacyArgs(env.project, "goal")
			a["agent_id"] = "spoofed"
			return a
		}},
		{"legacy project conflict", true, "legacy", func(env *atomicEnv) func(context.Context, string) (access.Policy, bool, error) { return provider(env) }, func(env *atomicEnv) map[string]any {
			return legacyArgs("other-project", "goal")
		}},
		{"continuity provider disabled", true, "continuity", func(env *atomicEnv) func(context.Context, string) (access.Policy, bool, error) {
			return func(context.Context, string) (access.Policy, bool, error) { return access.Policy{}, false, nil }
		}, func(env *atomicEnv) map[string]any { return contArgs(env, "disabled", env.root, env.project, "goal") }},
		{"legacy invalid policy", true, "legacy", func(env *atomicEnv) func(context.Context, string) (access.Policy, bool, error) {
			return func(_ context.Context, id string) (access.Policy, bool, error) {
				p := envPolicy(env, id)
				p.Mode = "invalid-mode"
				return p, true, nil
			}
		}, func(env *atomicEnv) map[string]any { return legacyArgs(env.project, "goal") }},
		{"continuity invalid policy", true, "continuity", func(env *atomicEnv) func(context.Context, string) (access.Policy, bool, error) {
			return func(_ context.Context, id string) (access.Policy, bool, error) {
				p := envPolicy(env, id)
				p.Identity.HostInstance = ""
				return p, true, nil
			}
		}, func(env *atomicEnv) map[string]any {
			return contArgs(env, "invalid-policy", env.root, env.project, "goal")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newAtomicEnv(t)
			srv := newAtomicServer(t, env, atomicServerOpts{managed: tc.managed, hostPolicy: tc.hostPolicy(env)})
			cs, ss := dialAtomic(t, ctx, srv)
			defer cs.Close()
			defer ss.Close()
			if _, text, failed := atomicStart(t, ctx, cs, tc.args(env)); !failed {
				t.Fatalf("managed %s start unexpectedly succeeded: %s", tc.branch, text)
			}
			if s, b, p := atomicCounts(t, ctx, env.db); s != 0 || b != 0 || p != 0 {
				t.Fatalf("rejected start persisted rows sessions=%d bindings=%d policies=%d", s, b, p)
			}
		})
	}
}

func TestManagedStartPolicyWriteFailureRollsBackAndRetries(t *testing.T) {
	ctx := context.Background()
	for _, branch := range []string{"continuity", "legacy"} {
		t.Run(branch, func(t *testing.T) {
			env := newAtomicEnv(t)
			srv := newAtomicServer(t, env, atomicServerOpts{managed: true, hostPolicy: envProvider(env)})
			if _, err := env.db.SQL().ExecContext(ctx, `CREATE TRIGGER atomic_fail_policy BEFORE INSERT ON session_access_policies BEGIN SELECT RAISE(ABORT,'synthetic policy write failure'); END`); err != nil {
				t.Fatal(err)
			}
			cs, ss := dialAtomic(t, ctx, srv)
			defer cs.Close()
			defer ss.Close()
			args := legacyArgs(env.project, "rollback goal")
			if branch == "continuity" {
				args = contArgs(env, "rollback-key", env.root, env.project, "rollback goal")
			}
			if _, text, failed := atomicStart(t, ctx, cs, args); !failed {
				t.Fatalf("policy write failure unexpectedly succeeded: %s", text)
			}
			if s, b, p := atomicCounts(t, ctx, env.db); s != 0 || b != 0 || p != 0 {
				t.Fatalf("failed policy write left rows sessions=%d bindings=%d policies=%d", s, b, p)
			}
			if _, err := env.db.SQL().ExecContext(ctx, `DROP TRIGGER atomic_fail_policy`); err != nil {
				t.Fatal(err)
			}
			cs2, ss2 := dialAtomic(t, ctx, srv)
			defer cs2.Close()
			defer ss2.Close()
			out, text, failed := atomicStart(t, ctx, cs2, args)
			if failed || out.SessionID == "" {
				t.Fatalf("retry after rollback failed=%v text=%s", failed, text)
			}
			s, b, p := atomicCounts(t, ctx, env.db)
			wantB := 0
			if branch == "continuity" {
				wantB = 1
			}
			if s != 1 || b != wantB || p != 1 {
				t.Fatalf("retry rows sessions=%d bindings=%d policies=%d", s, b, p)
			}
		})
	}
}

type atomicFailSaveRepo struct {
	*atomicRepo
}

func (r *atomicFailSaveRepo) SavePolicy(context.Context, access.Policy) error {
	return errors.New("synthetic wrapped policy save failure")
}

func TestManagedStartWrappedRepositorySaveFailureLeavesNoRows(t *testing.T) {
	ctx := context.Background()
	for _, branch := range []string{"continuity", "legacy"} {
		t.Run(branch, func(t *testing.T) {
			env := newAtomicEnv(t)
			repo := &atomicFailSaveRepo{atomicRepo: &atomicRepo{base: env.db.Access()}}
			srv := newAtomicServer(t, env, atomicServerOpts{managed: true, repo: repo, hostPolicy: envProvider(env)})
			cs, ss := dialAtomic(t, ctx, srv)
			defer cs.Close()
			defer ss.Close()
			args := legacyArgs(env.project, "wrapped save failure")
			if branch == "continuity" {
				args = contArgs(env, "wrapped-save-failure", env.root, env.project, "wrapped save failure")
			}
			if _, text, failed := atomicStart(t, ctx, cs, args); !failed {
				t.Fatalf("wrapped repository save failure unexpectedly succeeded: %s", text)
			}
			if s, b, p := atomicCounts(t, ctx, env.db); s != 0 || b != 0 || p != 0 {
				t.Fatalf("wrapped save failure rows sessions=%d bindings=%d policies=%d", s, b, p)
			}
		})
	}
}

func TestManagedContinuityLegalReplayEndedConflictAndRevocation(t *testing.T) {
	ctx := context.Background()
	t.Run("legal replay zero writes and same connection duplicate rejected", func(t *testing.T) {
		env := newAtomicEnv(t)
		srv := newAtomicServer(t, env, atomicServerOpts{managed: true, hostPolicy: envProvider(env)})
		args := contArgs(env, "replay-legal", env.root, env.project, "legal replay goal")
		cs1, ss1 := dialAtomic(t, ctx, srv)
		defer cs1.Close()
		defer ss1.Close()
		first, text, failed := atomicStart(t, ctx, cs1, args)
		if failed || first.Status != "applied" || first.SessionID == "" {
			t.Fatalf("first start failed=%v text=%s", failed, text)
		}
		var policyBefore string
		if err := env.db.SQL().QueryRowContext(ctx, `SELECT host_id||'|'||subject_id||'|'||project_id||'|'||workspace_id||'|'||host_instance||'|'||session_id||'|'||mode||'|'||writer_id||'|'||recall||'|'||inject||'|'||capture||'|'||touch||'|'||updated_at FROM session_access_policies WHERE session_id=?`, first.SessionID).Scan(&policyBefore); err != nil {
			t.Fatal(err)
		}
		if _, text, failed := atomicStart(t, ctx, cs1, args); !failed {
			t.Fatalf("same connection duplicate start unexpectedly succeeded: %s", text)
		}
		cs2, ss2 := dialAtomic(t, ctx, srv)
		defer cs2.Close()
		defer ss2.Close()
		second, text, failed := atomicStart(t, ctx, cs2, args)
		if failed || second.Status != "replayed" || second.SessionID != first.SessionID {
			t.Fatalf("legal replay failed=%v out=%+v text=%s", failed, second, text)
		}
		if s, b, p := atomicCounts(t, ctx, env.db); s != 1 || b != 1 || p != 1 {
			t.Fatalf("legal replay rows sessions=%d bindings=%d policies=%d", s, b, p)
		}
		var policyAfter string
		if err := env.db.SQL().QueryRowContext(ctx, `SELECT host_id||'|'||subject_id||'|'||project_id||'|'||workspace_id||'|'||host_instance||'|'||session_id||'|'||mode||'|'||writer_id||'|'||recall||'|'||inject||'|'||capture||'|'||touch||'|'||updated_at FROM session_access_policies WHERE session_id=?`, first.SessionID).Scan(&policyAfter); err != nil {
			t.Fatal(err)
		}
		if policyAfter != policyBefore {
			t.Fatalf("legal replay changed stored policy\nbefore=%s\nafter=%s", policyBefore, policyAfter)
		}
	})
	t.Run("ended replay rejected and original state unchanged", func(t *testing.T) {
		env := newAtomicEnv(t)
		srv := newAtomicServer(t, env, atomicServerOpts{managed: true, hostPolicy: envProvider(env)})
		args := contArgs(env, "replay-ended", env.root, env.project, "ended goal")
		cs1, ss1 := dialAtomic(t, ctx, srv)
		defer cs1.Close()
		defer ss1.Close()
		first, text, failed := atomicStart(t, ctx, cs1, args)
		if failed {
			t.Fatalf("initial start failed: %s", text)
		}
		if err := env.sessions.Close(ctx, session.CloseInput{ID: first.SessionID, Summary: "closed for replay test", Status: session.StatusFailed}); err != nil {
			t.Fatal(err)
		}
		before, err := env.sessions.Get(ctx, first.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		cs2, ss2 := dialAtomic(t, ctx, srv)
		defer cs2.Close()
		defer ss2.Close()
		if _, text, failed := atomicStart(t, ctx, cs2, args); !failed {
			t.Fatalf("ended replay unexpectedly succeeded: %s", text)
		}
		after, err := env.sessions.Get(ctx, first.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		if after.Status != before.Status || after.EndedAt == nil || after.EndedAt.IsZero() || after.Goal != before.Goal || after.Summary != before.Summary {
			t.Fatalf("ended replay changed session before=%+v after=%+v", before, after)
		}
		if s, b, p := atomicCounts(t, ctx, env.db); s != 1 || b != 1 || p != 1 {
			t.Fatalf("ended replay rows sessions=%d bindings=%d policies=%d", s, b, p)
		}
	})
	t.Run("hash conflict rejected without writes", func(t *testing.T) {
		env := newAtomicEnv(t)
		srv := newAtomicServer(t, env, atomicServerOpts{managed: true, hostPolicy: envProvider(env)})
		cs1, ss1 := dialAtomic(t, ctx, srv)
		defer cs1.Close()
		defer ss1.Close()
		first, text, failed := atomicStart(t, ctx, cs1, contArgs(env, "replay-conflict", env.root, env.project, "original goal"))
		if failed {
			t.Fatalf("initial start failed: %s", text)
		}
		cs2, ss2 := dialAtomic(t, ctx, srv)
		defer cs2.Close()
		defer ss2.Close()
		if _, text, failed := atomicStart(t, ctx, cs2, contArgs(env, "replay-conflict", env.root, env.project, "changed goal")); !failed {
			t.Fatalf("conflicting replay unexpectedly succeeded: %s", text)
		}
		sess, err := env.sessions.Get(ctx, first.SessionID)
		if err != nil || sess.Goal != "original goal" || sess.EndedAt != nil {
			t.Fatalf("conflicting replay changed session=%+v err=%v", sess, err)
		}
		if s, b, p := atomicCounts(t, ctx, env.db); s != 1 || b != 1 || p != 1 {
			t.Fatalf("conflicting replay rows sessions=%d bindings=%d policies=%d", s, b, p)
		}
	})
	t.Run("revoked replay does not resurrect policy or session", func(t *testing.T) {
		env := newAtomicEnv(t)
		srv := newAtomicServer(t, env, atomicServerOpts{managed: true, hostPolicy: envProvider(env)})
		args := contArgs(env, "replay-revoked", env.root, env.project, "revoked goal")
		cs1, ss1 := dialAtomic(t, ctx, srv)
		defer cs1.Close()
		defer ss1.Close()
		first, text, failed := atomicStart(t, ctx, cs1, args)
		if failed {
			t.Fatalf("initial start failed: %s", text)
		}
		if err := env.db.Access().(access.Revoker).RevokePolicy(ctx, first.SessionID); err != nil {
			t.Fatal(err)
		}
		cs2, ss2 := dialAtomic(t, ctx, srv)
		defer cs2.Close()
		defer ss2.Close()
		if _, text, failed := atomicStart(t, ctx, cs2, args); !failed {
			t.Fatalf("revoked replay unexpectedly succeeded: %s", text)
		}
		if s, b, p := atomicCounts(t, ctx, env.db); s != 1 || b != 1 || p != 0 {
			t.Fatalf("revoked replay rows sessions=%d bindings=%d policies=%d", s, b, p)
		}
		sess, err := env.sessions.Get(ctx, first.SessionID)
		if err != nil || sess.EndedAt != nil {
			t.Fatalf("revoked replay changed session=%+v err=%v", sess, err)
		}
	})
	t.Run("changed policy on replay rejected without overwrite", func(t *testing.T) {
		env := newAtomicEnv(t)
		srv1 := newAtomicServer(t, env, atomicServerOpts{managed: true, hostPolicy: envProvider(env)})
		args := contArgs(env, "replay-policy-change", env.root, env.project, "policy change goal")
		cs1, ss1 := dialAtomic(t, ctx, srv1)
		defer cs1.Close()
		defer ss1.Close()
		first, text, failed := atomicStart(t, ctx, cs1, args)
		if failed {
			t.Fatalf("initial start failed: %s", text)
		}
		before, err := env.db.Access().Policy(ctx, first.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		narrow := func(_ context.Context, id string) (access.Policy, bool, error) {
			p := envPolicy(env, id)
			p.Mode = access.ReadOnly
			return p, true, nil
		}
		srv2 := newAtomicServer(t, env, atomicServerOpts{managed: true, hostPolicy: narrow})
		cs2, ss2 := dialAtomic(t, ctx, srv2)
		defer cs2.Close()
		defer ss2.Close()
		if _, text, failed := atomicStart(t, ctx, cs2, args); !failed {
			t.Fatalf("policy-changing replay unexpectedly succeeded: %s", text)
		}
		after, err := env.db.Access().Policy(ctx, first.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		if after != before {
			t.Fatalf("replay overwrote policy before=%+v after=%+v", before, after)
		}
		if s, b, p := atomicCounts(t, ctx, env.db); s != 1 || b != 1 || p != 1 {
			t.Fatalf("policy-changing replay rows sessions=%d bindings=%d policies=%d", s, b, p)
		}
	})
}

func TestManagedLegacyDoesNotAddReplayProtocol(t *testing.T) {
	ctx := context.Background()
	env := newAtomicEnv(t)
	srv := newAtomicServer(t, env, atomicServerOpts{managed: true, hostPolicy: envProvider(env)})
	cs1, ss1 := dialAtomic(t, ctx, srv)
	defer cs1.Close()
	defer ss1.Close()
	first, text, failed := atomicStart(t, ctx, cs1, legacyArgs(env.project, "legacy goal"))
	if failed || first.SessionID == "" {
		t.Fatalf("first legacy start failed: %s", text)
	}
	cs2, ss2 := dialAtomic(t, ctx, srv)
	defer cs2.Close()
	defer ss2.Close()
	second, text, failed := atomicStart(t, ctx, cs2, legacyArgs(env.project, "legacy goal"))
	if failed || second.SessionID == "" || second.SessionID == first.SessionID {
		t.Fatalf("legacy second start failed=%v out=%+v text=%s", failed, second, text)
	}
	if s, b, p := atomicCounts(t, ctx, env.db); s != 2 || b != 0 || p != 2 {
		t.Fatalf("legacy starts rows sessions=%d bindings=%d policies=%d", s, b, p)
	}
}

func TestManagedStartSameConnectionDuplicateRejected(t *testing.T) {
	ctx := context.Background()
	for _, branch := range []string{"continuity", "legacy"} {
		t.Run(branch, func(t *testing.T) {
			env := newAtomicEnv(t)
			srv := newAtomicServer(t, env, atomicServerOpts{managed: true, hostPolicy: envProvider(env)})
			cs, ss := dialAtomic(t, ctx, srv)
			defer cs.Close()
			defer ss.Close()
			args := legacyArgs(env.project, "duplicate")
			if branch == "continuity" {
				args = contArgs(env, "duplicate-key", env.root, env.project, "duplicate")
			}
			first, text, failed := atomicStart(t, ctx, cs, args)
			if failed || first.SessionID == "" {
				t.Fatalf("first start failed: %s", text)
			}
			if _, text, failed := atomicStart(t, ctx, cs, args); !failed {
				t.Fatalf("duplicate start on same connection succeeded: %s", text)
			}
			s, b, p := atomicCounts(t, ctx, env.db)
			wantB := 0
			if branch == "continuity" {
				wantB = 1
			}
			if s != 1 || b != wantB || p != 1 {
				t.Fatalf("duplicate rows sessions=%d bindings=%d policies=%d", s, b, p)
			}
		})
	}
}

func TestManagedStartConcurrentFirstStart(t *testing.T) {
	ctx := context.Background()
	t.Run("same continuity key same request", func(t *testing.T) {
		env := newAtomicEnv(t)
		srv := newAtomicServer(t, env, atomicServerOpts{managed: true, hostPolicy: envProvider(env)})
		args := contArgs(env, "concurrent-same", env.root, env.project, "concurrent goal")
		type result struct {
			out    atomicStartOut
			text   string
			failed bool
		}
		results := make([]result, 2)
		var wg sync.WaitGroup
		for i := 0; i < 2; i++ {
			cs, ss := dialAtomic(t, ctx, srv)
			defer cs.Close()
			defer ss.Close()
			wg.Add(1)
			go func(i int, cs *mcpsdk.ClientSession) {
				defer wg.Done()
				out, text, failed := atomicStart(t, ctx, cs, args)
				results[i] = result{out, text, failed}
			}(i, cs)
		}
		wg.Wait()
		statuses := map[string]bool{}
		for i, r := range results {
			if r.failed || r.out.SessionID == "" {
				t.Fatalf("concurrent start %d failed=%v text=%s", i, r.failed, r.text)
			}
			if r.out.SessionID != results[0].out.SessionID {
				t.Fatalf("concurrent starts chose different sessions: %+v", results)
			}
			statuses[r.out.Status] = true
		}
		if !statuses["applied"] || !statuses["replayed"] {
			t.Fatalf("concurrent statuses=%v results=%+v", statuses, results)
		}
		if s, b, p := atomicCounts(t, ctx, env.db); s != 1 || b != 1 || p != 1 {
			t.Fatalf("concurrent same key rows sessions=%d bindings=%d policies=%d", s, b, p)
		}
	})
	t.Run("same continuity key conflicting requests", func(t *testing.T) {
		env := newAtomicEnv(t)
		srv := newAtomicServer(t, env, atomicServerOpts{managed: true, hostPolicy: envProvider(env)})
		args := []map[string]any{
			contArgs(env, "concurrent-conflict", env.root, env.project, "goal one"),
			contArgs(env, "concurrent-conflict", env.root, env.project, "goal two"),
		}
		type result struct {
			failed bool
			text   string
		}
		results := make([]result, 2)
		var wg sync.WaitGroup
		for i := 0; i < 2; i++ {
			cs, ss := dialAtomic(t, ctx, srv)
			defer cs.Close()
			defer ss.Close()
			wg.Add(1)
			go func(i int, cs *mcpsdk.ClientSession) {
				defer wg.Done()
				_, text, failed := atomicStart(t, ctx, cs, args[i])
				results[i] = result{failed, text}
			}(i, cs)
		}
		wg.Wait()
		failures := 0
		for _, r := range results {
			if r.failed {
				failures++
			}
		}
		if failures != 1 {
			t.Fatalf("conflicting concurrent starts failures=%d results=%+v", failures, results)
		}
		if s, b, p := atomicCounts(t, ctx, env.db); s != 1 || b != 1 || p != 1 {
			t.Fatalf("concurrent conflict rows sessions=%d bindings=%d policies=%d", s, b, p)
		}
	})
	t.Run("different continuity keys", func(t *testing.T) {
		env := newAtomicEnv(t)
		srv := newAtomicServer(t, env, atomicServerOpts{managed: true, hostPolicy: envProvider(env)})
		args := []map[string]any{
			contArgs(env, "concurrent-a", env.root, env.project, "goal a"),
			contArgs(env, "concurrent-b", env.root, env.project, "goal b"),
		}
		ids := make([]string, 2)
		var wg sync.WaitGroup
		for i := 0; i < 2; i++ {
			cs, ss := dialAtomic(t, ctx, srv)
			defer cs.Close()
			defer ss.Close()
			wg.Add(1)
			go func(i int, cs *mcpsdk.ClientSession) {
				defer wg.Done()
				out, text, failed := atomicStart(t, ctx, cs, args[i])
				if failed || out.SessionID == "" || out.Status != "applied" {
					t.Errorf("concurrent key %d failed=%v out=%+v text=%s", i, failed, out, text)
					return
				}
				ids[i] = out.SessionID
			}(i, cs)
		}
		wg.Wait()
		if ids[0] == "" || ids[1] == "" || ids[0] == ids[1] {
			t.Fatalf("different concurrent keys ids=%v", ids)
		}
		if s, b, p := atomicCounts(t, ctx, env.db); s != 2 || b != 2 || p != 2 {
			t.Fatalf("different concurrent keys rows sessions=%d bindings=%d policies=%d", s, b, p)
		}
	})
	t.Run("same connection concurrent duplicate", func(t *testing.T) {
		env := newAtomicEnv(t)
		srv := newAtomicServer(t, env, atomicServerOpts{managed: true, hostPolicy: envProvider(env)})
		cs, ss := dialAtomic(t, ctx, srv)
		defer cs.Close()
		defer ss.Close()
		args := contArgs(env, "concurrent-conn", env.root, env.project, "goal")
		results := make([]bool, 2)
		var wg sync.WaitGroup
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				_, _, failed := atomicStart(t, ctx, cs, args)
				results[i] = failed
			}(i)
		}
		wg.Wait()
		if results[0] == results[1] {
			t.Fatalf("same connection concurrent starts failed flags=%v, want one success and one failure", results)
		}
		if s, b, p := atomicCounts(t, ctx, env.db); s != 1 || b != 1 || p != 1 {
			t.Fatalf("same connection concurrent rows sessions=%d bindings=%d policies=%d", s, b, p)
		}
	})
}

func TestManagedStartNonAuthorizationPrewarmFailureKeepsSuccess(t *testing.T) {
	ctx := context.Background()
	for _, branch := range []string{"continuity", "legacy"} {
		t.Run(branch, func(t *testing.T) {
			env := newAtomicEnv(t)
			srv := newAtomicServer(t, env, atomicServerOpts{managed: true, hostPolicy: envProvider(env), composer: failingAtomicComposer{}})
			cs, ss := dialAtomic(t, ctx, srv)
			defer cs.Close()
			defer ss.Close()
			args := legacyArgs(env.project, "prewarm failure")
			if branch == "continuity" {
				args = contArgs(env, "prewarm-fail-key", env.root, env.project, "prewarm failure")
			}
			out, text, failed := atomicStart(t, ctx, cs, args)
			if failed || out.SessionID == "" || out.ContextStatus != "unavailable" {
				t.Fatalf("prewarm failure start failed=%v out=%+v text=%s", failed, out, text)
			}
			s, b, p := atomicCounts(t, ctx, env.db)
			wantB := 0
			if branch == "continuity" {
				wantB = 1
			}
			if s != 1 || b != wantB || p != 1 {
				t.Fatalf("prewarm failure rows sessions=%d bindings=%d policies=%d", s, b, p)
			}
			if _, found, err := access.LoadEffective(ctx, env.db.Access(), out.SessionID, env.subject, env.project); err != nil || !found {
				t.Fatalf("authorization not preserved after prewarm failure found=%v err=%v", found, err)
			}
			if text, isErr := callStockTool(t, ctx, cs, "mnemos_save", map[string]any{"title": "after prewarm fail", "content": "authorized write after failed prewarm", "type": "pattern", "importance": 5}); isErr {
				t.Fatalf("bound tool call failed after non-auth prewarm failure: %s", text)
			}
		})
	}
}

func TestManagedStartPostCommitPrePublishAuthFailureKeepsRecordNoPublish(t *testing.T) {
	ctx := context.Background()
	for _, branch := range []string{"continuity", "legacy"} {
		t.Run(branch, func(t *testing.T) {
			env := newAtomicEnv(t)
			repo := &atomicRepo{base: env.db.Access(), on: func(int, string) error {
				return errors.New("synthetic authorization read failure")
			}}
			srv := newAtomicServer(t, env, atomicServerOpts{managed: true, repo: repo, hostPolicy: envProvider(env)})
			cs, ss := dialAtomic(t, ctx, srv)
			defer cs.Close()
			defer ss.Close()
			args := legacyArgs(env.project, "prepublish auth fail")
			if branch == "continuity" {
				args = contArgs(env, "prepublish-auth-fail", env.root, env.project, "prepublish auth fail")
			}
			if _, text, failed := atomicStart(t, ctx, cs, args); !failed {
				t.Fatalf("pre-publish auth failure unexpectedly succeeded: %s", text)
			}
			s, b, p := atomicCounts(t, ctx, env.db)
			wantB := 0
			if branch == "continuity" {
				wantB = 1
			}
			if s != 1 || b != wantB || p != 1 {
				t.Fatalf("pre-publish failure records sessions=%d bindings=%d policies=%d", s, b, p)
			}
			if _, err := cs.ReadResource(ctx, &mcpsdk.ReadResourceParams{URI: "mnemos://session/current"}); err == nil {
				t.Fatal("pre-publish auth failure published a current session mapping")
			}
			if text, failed := callStockTool(t, ctx, cs, "mnemos_save", map[string]any{"title": "blocked", "content": "must not save", "type": "pattern", "importance": 5}); !failed {
				t.Fatalf("tool call succeeded after pre-publish auth failure: %s", text)
			}
		})
	}
}

func TestManagedStartPostPublishRevocationBlocksPrewarmAndTools(t *testing.T) {
	ctx := context.Background()
	for _, branch := range []string{"continuity", "legacy"} {
		t.Run(branch+" revoke before prewarm", func(t *testing.T) {
			env := newAtomicEnv(t)
			var revokedSession string
			repo := &atomicRepo{base: env.db.Access()}
			repo.on = func(n int, sessionID string) error {
				if n == 2 {
					revokedSession = sessionID
					if err := repo.base.(access.Revoker).RevokePolicy(ctx, sessionID); err != nil {
						t.Errorf("revoke policy: %v", err)
					}
					return sql.ErrNoRows
				}
				return nil
			}
			srv := newAtomicServer(t, env, atomicServerOpts{managed: true, repo: repo, hostPolicy: envProvider(env)})
			cs, ss := dialAtomic(t, ctx, srv)
			defer cs.Close()
			defer ss.Close()
			args := legacyArgs(env.project, "post-publish revoke")
			if branch == "continuity" {
				args = contArgs(env, "post-publish-revoke", env.root, env.project, "post-publish revoke")
			}
			_, text, failed := atomicStart(t, ctx, cs, args)
			if !failed {
				t.Fatalf("post-publish revocation returned success: %s", text)
			}
			if revokedSession == "" || repo.calls() < 2 {
				t.Fatalf("revocation did not happen after publish: session=%q calls=%d", revokedSession, repo.calls())
			}
			s, b, p := atomicCounts(t, ctx, env.db)
			wantB := 0
			if branch == "continuity" {
				wantB = 1
			}
			if s != 1 || b != wantB || p != 0 {
				t.Fatalf("post-publish revocation rows sessions=%d bindings=%d policies=%d", s, b, p)
			}
			if _, err := cs.ReadResource(ctx, &mcpsdk.ReadResourceParams{URI: "mnemos://session/current"}); err == nil {
				t.Fatal("revoked session still allowed resource read")
			}
			if text, failed := callStockTool(t, ctx, cs, "mnemos_save", map[string]any{"title": "revoked", "content": "must not save", "type": "pattern", "importance": 5}); !failed {
				t.Fatalf("revoked session allowed tool write: %s", text)
			}
		})
		t.Run(branch+" revoke after success blocks tools and resources", func(t *testing.T) {
			env := newAtomicEnv(t)
			srv := newAtomicServer(t, env, atomicServerOpts{managed: true, hostPolicy: envProvider(env)})
			cs, ss := dialAtomic(t, ctx, srv)
			defer cs.Close()
			defer ss.Close()
			args := legacyArgs(env.project, "revoke after success")
			if branch == "continuity" {
				args = contArgs(env, "revoke-after-success", env.root, env.project, "revoke after success")
			}
			out, text, failed := atomicStart(t, ctx, cs, args)
			if failed || out.SessionID == "" {
				t.Fatalf("start failed: %s", text)
			}
			if err := env.db.Access().(access.Revoker).RevokePolicy(ctx, out.SessionID); err != nil {
				t.Fatal(err)
			}
			if text, failed := callStockTool(t, ctx, cs, "mnemos_save", map[string]any{"title": "revoked after", "content": "must not save", "type": "pattern", "importance": 5}); !failed {
				t.Fatalf("tool write succeeded after revocation: %s", text)
			}
			if _, err := cs.ReadResource(ctx, &mcpsdk.ReadResourceParams{URI: "mnemos://session/current"}); err == nil {
				t.Fatal("resource read succeeded after revocation")
			}
			s, _, p := atomicCounts(t, ctx, env.db)
			if s != 1 || p != 0 {
				t.Fatalf("revocation deleted session or kept policy sessions=%d policies=%d", s, p)
			}
		})
	}
}

func TestUnmanagedSessionStartCompatibility(t *testing.T) {
	ctx := context.Background()
	env := newAtomicEnv(t)
	srv := newAtomicServer(t, env, atomicServerOpts{managed: false})
	cs1, ss1 := dialAtomic(t, ctx, srv)
	defer cs1.Close()
	defer ss1.Close()
	first, text, failed := atomicStart(t, ctx, cs1, contArgs(env, "unmanaged-cont", env.root, "custom-project", "unmanaged goal"))
	if failed || first.SessionID == "" || first.Status != "applied" || first.ContextStatus != "available" {
		t.Fatalf("unmanaged continuity failed=%v out=%+v text=%s", failed, first, text)
	}
	cs2, ss2 := dialAtomic(t, ctx, srv)
	defer cs2.Close()
	defer ss2.Close()
	second, text, failed := atomicStart(t, ctx, cs2, map[string]any{"agent_id": "independent-agent", "project": "independent-project", "goal": "unmanaged legacy"})
	if failed || second.SessionID == "" {
		t.Fatalf("unmanaged legacy failed=%v text=%s", failed, text)
	}
	if s, b, p := atomicCounts(t, ctx, env.db); s != 2 || b != 1 || p != 0 {
		t.Fatalf("unmanaged rows sessions=%d bindings=%d policies=%d", s, b, p)
	}
}
