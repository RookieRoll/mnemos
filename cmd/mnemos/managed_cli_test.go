package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/continuity"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/storage"
)

type managedCLIFixture struct {
	home, root, configPath, dbPath, project, subject, workspaceKey string
}

func newManagedCLIFixture(t *testing.T, managed bool) managedCLIFixture {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("MNEMOS_CONFIG", "")
	root := filepath.Join(home, "synthetic-workspace")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(home, "state.db")
	configPath := filepath.Join(home, ".mnemos", "config.toml")
	if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
		t.Fatal(err)
	}
	cfgText := fmt.Sprintf("[storage]\npath = %q\n[embedding]\nprovider = \"none\"\n[access]\nmanaged = %t\nmode = \"read_write\"\nwriter_id = \"default\"\nrecall = true\ninject = true\ncapture = true\ntouch = true\n", dbPath, managed)
	if err := os.WriteFile(configPath, []byte(cfgText), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	workspace, err := (continuity.LocalResolver{}).Resolve(ctx, root, root)
	if err != nil {
		t.Fatal(err)
	}
	return managedCLIFixture{home: home, root: root, configPath: configPath, dbPath: dbPath, project: "synthetic-project", subject: "default", workspaceKey: workspace.Key}
}

func (f managedCLIFixture) policy(sessionID string) access.Policy {
	return access.Policy{
		Identity: access.Identity{HostID: "synthetic-host", SubjectID: f.subject, ProjectID: f.project, WorkspaceID: f.workspaceKey, HostInstance: "synthetic-instance", SessionID: sessionID},
		Mode:     access.ReadWrite, WriterID: f.subject, Recall: true, Inject: true, Capture: true, Touch: true,
	}
}

func (f managedCLIFixture) provider(_ context.Context, sessionID string) (access.Policy, bool, error) {
	return f.policy(sessionID), true, nil
}

func (f managedCLIFixture) continuityPayload(startKey string) string {
	encoded, _ := json.Marshal(map[string]any{
		"protocol_version": 1, "start_key": startKey, "harness_kind": "pi",
		"cwd": f.root, "workspace_root": f.root, "agent_id": f.subject, "project": f.project, "goal": "synthetic managed task",
	})
	return string(encoded)
}

func (f managedCLIFixture) openDB(t *testing.T) *storage.DB {
	t.Helper()
	db, err := storage.Open(context.Background(), f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func TestManagedCLIRequiresTrustedHostBinding(t *testing.T) {
	f := newManagedCLIFixture(t, true)
	ctx := context.Background()
	var callErr error
	out := captureStdout(t, func() {
		callErr = runContinuity(ctx, []string{"open", "--payload", f.continuityPayload("missing-binding")})
	})
	if callErr == nil || !strings.Contains(out, `"code":"denied"`) {
		t.Fatalf("managed continuity without binding err=%v out=%s", callErr, out)
	}
	if _, err := os.Stat(f.dbPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("managed open touched storage without binding: %v", err)
	}
	err := runHook(ctx, []string{"user-prompt", "--format", "json", "--payload", fmt.Sprintf(`{"hook_event_name":"UserPromptSubmit","cwd":%q,"prompt":"managed rule"}`, f.root)})
	if !errors.Is(err, access.ErrDenied) {
		t.Fatalf("managed hook without binding error=%v", err)
	}
	if _, err := os.Stat(f.dbPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("managed hook touched storage without binding: %v", err)
	}
	err = runPrewarm(ctx, []string{"--project", f.project, "--format", "json"})
	if !errors.Is(err, access.ErrDenied) {
		t.Fatalf("managed prewarm without binding error=%v", err)
	}
	if _, err := os.Stat(f.dbPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("managed prewarm touched storage without binding: %v", err)
	}
}

func TestManagedCLIContinuityOpenHooksAndPiIsolation(t *testing.T) {
	f := newManagedCLIFixture(t, true)
	ctx := context.Background()
	openCtx := withTrustedHostBinding(ctx, trustedHostBinding{Policy: f.provider})
	var openErr error
	out := captureStdout(t, func() {
		openErr = runContinuity(openCtx, []string{"open", "--payload", f.continuityPayload("pi-start-a")})
	})
	if openErr != nil {
		t.Fatalf("managed continuity open: %v out=%s", openErr, out)
	}
	var opened struct {
		SessionID     string `json:"session_id"`
		Status        string `json:"status"`
		Project       string `json:"project"`
		ContextStatus string `json:"context_status"`
	}
	if err := json.Unmarshal([]byte(out), &opened); err != nil || opened.SessionID == "" || opened.Status != "applied" || opened.Project != f.project || opened.ContextStatus != "available" {
		t.Fatalf("managed continuity open result=%+v err=%v raw=%s", opened, err, out)
	}
	sessionA := opened.SessionID
	db := f.openDB(t)
	effective, found, err := access.LoadEffective(ctx, db.Access(), sessionA, f.subject, f.project)
	if err != nil || !found || !effective.Write || effective.Identity.WorkspaceID != f.workspaceKey {
		t.Fatalf("persisted host policy effective=%+v found=%v err=%v", effective, found, err)
	}
	boundCtx := access.WithEffective(ctx, effective)
	mem := memory.NewService(memory.Config{Store: db.Observations()})
	if _, err := mem.Save(boundCtx, memory.SaveInput{Title: "managed rule", Content: "synthetic-project managed rule detail applies here", Type: memory.TypeCorrection, Importance: 8}); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Save(ctx, memory.SaveInput{AgentID: f.subject, Project: "other-project", Title: "foreign secret", Content: "foreign secret must stay isolated", Type: memory.TypeCorrection, Importance: 8}); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	preboundA := withTrustedHostBinding(ctx, trustedHostBinding{SessionID: sessionA})
	// Prewarm read-only composition uses the prebound session and bound project.
	var prewarmErr error
	out = captureStdout(t, func() {
		prewarmErr = runPrewarm(preboundA, []string{"--open-session=false", "--format", "json", "--payload", fmt.Sprintf(`{"hook_event_name":"SessionStart","cwd":%q,"session_id":%q}`, f.root, sessionA)})
	})
	if prewarmErr != nil {
		t.Fatalf("managed prewarm read-only: %v", prewarmErr)
	}
	var prewarmOut struct {
		SessionID string `json:"session_id"`
		Project   string `json:"project"`
		Text      string `json:"text"`
	}
	if err := json.Unmarshal([]byte(out), &prewarmOut); err != nil || prewarmOut.SessionID != sessionA || prewarmOut.Project != f.project || !strings.Contains(prewarmOut.Text, "managed rule") || strings.Contains(prewarmOut.Text, "foreign secret") {
		t.Fatalf("managed prewarm out=%+v err=%v raw=%s", prewarmOut, err, out)
	}
	var hookErr error
	out = captureStdout(t, func() {
		hookErr = runHook(preboundA, []string{"user-prompt", "--format", "json", "--payload", fmt.Sprintf(`{"hook_event_name":"UserPromptSubmit","cwd":%q,"prompt":"managed rule detail","session_id":%q}`, f.root, sessionA)})
	})
	if hookErr != nil {
		t.Fatalf("managed user-prompt: %v", hookErr)
	}
	var promptOut struct {
		SessionID string `json:"session_id"`
		Context   string `json:"context"`
	}
	if err := json.Unmarshal([]byte(out), &promptOut); err != nil || promptOut.SessionID != sessionA || strings.Contains(promptOut.Context, "foreign secret") {
		t.Fatalf("managed prompt out=%+v err=%v raw=%s", promptOut, err, out)
	}
	if err := runHook(preboundA, []string{"user-prompt", "--format", "json", "--payload", fmt.Sprintf(`{"hook_event_name":"UserPromptSubmit","cwd":%q,"prompt":"managed rule detail","session_id":"forged-session"}`, f.root)}); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("managed prompt with forged payload session error=%v", err)
	}
	out = captureStdout(t, func() {
		hookErr = runHook(preboundA, []string{"pre-tool", "--format", "json", "--payload", fmt.Sprintf(`{"hook_event_name":"PreToolUse","cwd":%q,"tool_name":"Edit","tool_input":{"file_path":"a.go"},"session_id":%q}`, f.root, sessionA)})
	})
	if hookErr != nil {
		t.Fatalf("managed pre-tool: %v", hookErr)
	}
	out = captureStdout(t, func() {
		hookErr = runHook(preboundA, []string{"pre-tool", "--guardrail-only", "--format", "json", "--payload", fmt.Sprintf(`{"hook_event_name":"PreToolUse","cwd":%q,"tool_name":"Edit","tool_input":{"file_path":"a.go"},"session_id":%q}`, f.root, sessionA)})
	})
	if hookErr != nil || !strings.Contains(out, `"block":false`) {
		t.Fatalf("managed guardrail pre-tool err=%v out=%s", hookErr, out)
	}
	out = captureStdout(t, func() {
		hookErr = runHook(preboundA, []string{"post-compact", "--format", "json", "--payload", fmt.Sprintf(`{"hook_event_name":"PostCompact","cwd":%q,"session_id":%q}`, f.root, sessionA)})
	})
	if hookErr != nil {
		t.Fatalf("managed post-compact: %v", hookErr)
	}
	if err := runHook(preboundA, []string{"post-tool", "--format", "json", "--payload", fmt.Sprintf(`{"hook_event_name":"PostToolUse","cwd":%q,"tool_name":"Edit","tool_input":{"file_path":"a.go"},"session_id":%q}`, f.root, sessionA)}); err != nil {
		t.Fatalf("managed post-tool: %v", err)
	}
	db = f.openDB(t)
	hot, err := db.Touches().Hot(ctx, f.subject, f.project, 5)
	if err != nil || len(hot) != 1 || hot[0].Path != "a.go" {
		t.Fatalf("managed touch hot=%+v err=%v", hot, err)
	}
	foreign, err := db.Touches().Hot(ctx, f.subject, "other-project", 5)
	if err != nil || len(foreign) != 0 {
		t.Fatalf("managed touch leaked project hot=%+v err=%v", foreign, err)
	}
	_ = db.Close()

	// Session recovery isolation: task A's private checkpoint cannot enter task B's prewarm.
	checkpointPayload, _ := json.Marshal(map[string]any{
		"protocol_version": 1, "session_id": sessionA, "agent_id": f.subject, "cwd": f.root, "workspace_root": f.root,
		"action": "save", "expected_revision": 0, "request_id": "cp-a", "visibility": "owner",
		"payload": map[string]any{"task": "task A", "state": "active", "summary": "PRIVATE-A-CHECKPOINT"},
	})
	out = captureStdout(t, func() {
		openErr = runContinuity(preboundA, []string{"checkpoint", "--payload", string(checkpointPayload)})
	})
	if openErr != nil {
		t.Fatalf("managed checkpoint A: %v out=%s", openErr, out)
	}
	out = captureStdout(t, func() {
		openErr = runContinuity(openCtx, []string{"open", "--payload", f.continuityPayload("pi-start-b")})
	})
	if openErr != nil {
		t.Fatalf("managed continuity open B: %v out=%s", openErr, out)
	}
	var openedB struct {
		SessionID string `json:"session_id"`
		Prewarm   string `json:"prewarm"`
	}
	if err := json.Unmarshal([]byte(out), &openedB); err != nil || openedB.SessionID == "" || openedB.SessionID == sessionA {
		t.Fatalf("task B reused task A identity: A=%s B=%+v err=%v raw=%s", sessionA, openedB, err, out)
	}
	if strings.Contains(openedB.Prewarm, "PRIVATE-A-CHECKPOINT") {
		t.Fatalf("task B prewarm inherited task A checkpoint: %s", openedB.Prewarm)
	}

	// Session end closes only the bound session and never sweeps foreign projects.
	db = f.openDB(t)
	if _, err := db.SQL().ExecContext(ctx, `INSERT INTO sessions(id,agent_id,project,goal,started_at) VALUES('foreign-stale','other','other-project','foreign',datetime('now','-48 hours'))`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if err := runHook(preboundA, []string{"session-end", "--format", "json", "--payload", fmt.Sprintf(`{"hook_event_name":"SessionEnd","cwd":%q,"reason":"shutdown","session_id":%q}`, f.root, sessionA)}); err != nil {
		t.Fatalf("managed session-end: %v", err)
	}
	db = f.openDB(t)
	var endedA *string
	if err := db.SQL().QueryRowContext(ctx, `SELECT ended_at FROM sessions WHERE id=?`, sessionA).Scan(&endedA); err != nil || endedA == nil {
		t.Fatalf("managed own session not ended: %v err=%v", endedA, err)
	}
	var foreignEnded *string
	if err := db.SQL().QueryRowContext(ctx, `SELECT ended_at FROM sessions WHERE id='foreign-stale'`).Scan(&foreignEnded); err != nil || foreignEnded != nil {
		t.Fatalf("managed session-end swept foreign session: %v err=%v", foreignEnded, err)
	}
	_ = db.Close()
	err = runHook(preboundA, []string{"user-prompt", "--format", "json", "--payload", fmt.Sprintf(`{"hook_event_name":"UserPromptSubmit","cwd":%q,"prompt":"stale task A","session_id":%q}`, f.root, sessionA)})
	if !errors.Is(err, access.ErrDenied) {
		t.Fatalf("ended session hook error=%v", err)
	}

	// Revocation denies an active managed session without falling back to legacy.
	out = captureStdout(t, func() {
		openErr = runContinuity(openCtx, []string{"open", "--payload", f.continuityPayload("pi-start-c")})
	})
	var openedC struct {
		SessionID string `json:"session_id"`
	}
	if openErr != nil || json.Unmarshal([]byte(out), &openedC) != nil || openedC.SessionID == "" {
		t.Fatalf("managed open C: err=%v out=%s", openErr, out)
	}
	db = f.openDB(t)
	if err := db.Access().(access.Revoker).RevokePolicy(ctx, openedC.SessionID); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	preboundC := withTrustedHostBinding(ctx, trustedHostBinding{SessionID: openedC.SessionID})
	err = runHook(preboundC, []string{"user-prompt", "--format", "json", "--payload", fmt.Sprintf(`{"hook_event_name":"UserPromptSubmit","cwd":%q,"prompt":"revoked","session_id":%q}`, f.root, openedC.SessionID)})
	if !errors.Is(err, access.ErrDenied) {
		t.Fatalf("revoked session hook error=%v", err)
	}
}

func TestManagedCLIHookCapabilitiesAndContinuityRecall(t *testing.T) {
	f := newManagedCLIFixture(t, true)
	ctx := context.Background()
	db := f.openDB(t)
	cases := []struct {
		id      string
		mode    access.Mode
		recall  bool
		inject  bool
		capture bool
		touch   bool
	}{
		{"no-touch", access.ReadWrite, true, true, true, false},
		{"no-recall", access.ReadOnly, false, true, false, true},
		{"no-inject", access.ReadOnly, true, false, true, true},
		{"closed", access.Closed, true, true, true, true},
	}
	for _, tc := range cases {
		if _, err := db.SQL().ExecContext(ctx, `INSERT INTO sessions(id,agent_id,project,goal) VALUES(?,?,?,'capability fixture')`, tc.id, f.subject, f.project); err != nil {
			t.Fatal(err)
		}
		policy := access.Policy{Identity: access.Identity{HostID: "synthetic-host", SubjectID: f.subject, ProjectID: f.project, WorkspaceID: f.workspaceKey, HostInstance: "synthetic-instance", SessionID: tc.id}, Mode: tc.mode, WriterID: f.subject, Recall: tc.recall, Inject: tc.inject, Capture: tc.capture, Touch: tc.touch}
		if err := db.Access().SavePolicy(ctx, policy); err != nil {
			t.Fatal(err)
		}
	}
	_ = db.Close()
	hook := func(id, sub, payload string) error {
		prebound := withTrustedHostBinding(ctx, trustedHostBinding{SessionID: id})
		return runHook(prebound, []string{sub, "--format", "json", "--payload", payload})
	}
	if err := hook("no-touch", "post-tool", fmt.Sprintf(`{"hook_event_name":"PostToolUse","cwd":%q,"tool_name":"Edit","tool_input":{"file_path":"denied.go"},"session_id":"no-touch"}`, f.root)); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("post-tool without touch capability error=%v", err)
	}
	if err := hook("no-recall", "user-prompt", fmt.Sprintf(`{"hook_event_name":"UserPromptSubmit","cwd":%q,"prompt":"query","session_id":"no-recall"}`, f.root)); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("user-prompt without recall error=%v", err)
	}
	if err := hook("no-inject", "user-prompt", fmt.Sprintf(`{"hook_event_name":"UserPromptSubmit","cwd":%q,"prompt":"query","session_id":"no-inject"}`, f.root)); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("user-prompt without inject error=%v", err)
	}
	if err := hook("closed", "post-tool", fmt.Sprintf(`{"hook_event_name":"PostToolUse","cwd":%q,"tool_name":"Edit","tool_input":{"file_path":"closed.go"},"session_id":"closed"}`, f.root)); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("closed post-tool error=%v", err)
	}
	// Recovery context requires recall; own checkpoint remains available.
	prebound := withTrustedHostBinding(ctx, trustedHostBinding{SessionID: "no-recall"})
	contextPayload, _ := json.Marshal(map[string]any{"protocol_version": 1, "session_id": "no-recall", "agent_id": f.subject, "cwd": f.root, "workspace_root": f.root, "task": "recover"})
	var callErr error
	out := captureStdout(t, func() {
		callErr = runContinuity(prebound, []string{"context", "--payload", string(contextPayload)})
	})
	if callErr == nil || !strings.Contains(out, `"code":"denied"`) {
		t.Fatalf("continuity context without recall err=%v out=%s", callErr, out)
	}
}

func TestIndependentPiLifecycleUnchangedWithoutManagedBinding(t *testing.T) {
	f := newManagedCLIFixture(t, false)
	ctx := context.Background()
	var callErr error
	out := captureStdout(t, func() {
		callErr = runContinuity(ctx, []string{"open", "--payload", f.continuityPayload("independent-start")})
	})
	if callErr != nil {
		t.Fatalf("independent continuity open: %v out=%s", callErr, out)
	}
	var opened struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal([]byte(out), &opened); err != nil || opened.SessionID == "" {
		t.Fatalf("independent open result=%s err=%v", out, err)
	}
	out = captureStdout(t, func() {
		callErr = runHook(ctx, []string{"user-prompt", "--format", "json", "--payload", fmt.Sprintf(`{"hook_event_name":"UserPromptSubmit","cwd":%q,"prompt":"independent prompt","session_id":%q}`, f.root, opened.SessionID)})
	})
	if callErr != nil {
		t.Fatalf("independent user-prompt: %v", callErr)
	}
	db := f.openDB(t)
	defer db.Close()
	var policies int
	if err := db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM session_access_policies`).Scan(&policies); err != nil || policies != 0 {
		t.Fatalf("independent path wrote access policies=%d err=%v", policies, err)
	}
}

func TestManagedCLIPrewarmOpenAndStorageFailureFailClosed(t *testing.T) {
	f := newManagedCLIFixture(t, true)
	ctx := context.Background()
	openCtx := withTrustedHostBinding(ctx, trustedHostBinding{Policy: f.provider})
	var callErr error
	out := captureStdout(t, func() {
		callErr = runPrewarm(openCtx, []string{"--project", f.project, "--format", "json", "--payload", fmt.Sprintf(`{"hook_event_name":"SessionStart","cwd":%q,"session_id":"host-session-a"}`, f.root)})
	})
	if callErr != nil {
		t.Fatalf("managed prewarm open: %v", callErr)
	}
	var opened struct {
		SessionID string `json:"session_id"`
		Project   string `json:"project"`
		Text      string `json:"text"`
	}
	if err := json.Unmarshal([]byte(out), &opened); err != nil || opened.SessionID == "" || opened.Project != f.project {
		t.Fatalf("managed prewarm open result=%+v err=%v raw=%s", opened, err, out)
	}
	db := f.openDB(t)
	if _, found, err := access.LoadEffective(ctx, db.Access(), opened.SessionID, f.subject, f.project); err != nil || !found {
		t.Fatalf("prewarm-open policy not persisted: found=%v err=%v", found, err)
	}
	_ = db.Close()
	// Exact retry (same host session/project/root) reuses the same session and policy.
	replayArgs := []string{"--project", f.project, "--format", "json", "--payload", fmt.Sprintf(`{"hook_event_name":"SessionStart","cwd":%q,"session_id":"host-session-a"}`, f.root)}
	out = captureStdout(t, func() { callErr = runPrewarm(openCtx, replayArgs) })
	var replayed struct {
		SessionID string `json:"session_id"`
	}
	if callErr != nil || json.Unmarshal([]byte(out), &replayed) != nil || replayed.SessionID != opened.SessionID {
		t.Fatalf("managed prewarm exact retry err=%v out=%s want session %s", callErr, out, opened.SessionID)
	}
	// Changed project or root cannot adopt the existing bound session.
	out = captureStdout(t, func() {
		callErr = runPrewarm(openCtx, []string{"--project", "other-project", "--format", "json", "--payload", fmt.Sprintf(`{"hook_event_name":"SessionStart","cwd":%q,"session_id":"host-session-a"}`, f.root)})
	})
	if callErr == nil {
		t.Fatalf("managed prewarm wrong project unexpectedly succeeded: %s", out)
	}
	out = captureStdout(t, func() {
		callErr = runPrewarm(openCtx, []string{"--project", f.project, "--format", "json", "--payload", fmt.Sprintf(`{"hook_event_name":"SessionStart","cwd":%q,"session_id":"host-session-a"}`, t.TempDir())})
	})
	if callErr == nil {
		t.Fatalf("managed prewarm wrong root unexpectedly succeeded: %s", out)
	}
	noInjectCtx := withTrustedHostBinding(ctx, trustedHostBinding{Policy: func(_ context.Context, sessionID string) (access.Policy, bool, error) {
		policy := f.policy(sessionID)
		policy.Inject = false
		return policy, true, nil
	}})
	out = captureStdout(t, func() {
		callErr = runPrewarm(noInjectCtx, []string{"--project", f.project, "--format", "json", "--payload", fmt.Sprintf(`{"hook_event_name":"SessionStart","cwd":%q,"session_id":"host-inject-false"}`, f.root)})
	})
	if callErr == nil {
		t.Fatalf("managed prewarm without inject capability unexpectedly succeeded: %s", out)
	}
	prebound := withTrustedHostBinding(ctx, trustedHostBinding{SessionID: opened.SessionID})
	if err := runHook(prebound, []string{"post-tool", "--format", "json", "--payload", fmt.Sprintf(`{"hook_event_name":"PostToolUse","cwd":%q,"tool_name":"Edit","tool_input":{"file_path":"prewarm.go"},"session_id":%q}`, f.root, opened.SessionID)}); err != nil {
		t.Fatalf("hook after prewarm open: %v", err)
	}

	// Storage failure must reject, not degrade to legacy behavior.
	broken := newManagedCLIFixture(t, true)
	if err := os.WriteFile(broken.dbPath, []byte("not a sqlite database"), 0o600); err != nil {
		t.Fatal(err)
	}
	brokenCtx := withTrustedHostBinding(context.Background(), trustedHostBinding{SessionID: "session-x"})
	err := runHook(brokenCtx, []string{"post-tool", "--format", "json", "--payload", fmt.Sprintf(`{"hook_event_name":"PostToolUse","cwd":%q,"tool_name":"Edit","tool_input":{"file_path":"x.go"},"session_id":"session-x"}`, broken.root)})
	if err == nil {
		t.Fatal("managed hook with storage failure unexpectedly succeeded")
	}
	err = runPrewarm(withTrustedHostBinding(context.Background(), trustedHostBinding{Policy: broken.provider}), []string{"--project", broken.project, "--format", "json", "--payload", fmt.Sprintf(`{"hook_event_name":"SessionStart","cwd":%q,"session_id":"session-x"}`, broken.root)})
	if err == nil {
		t.Fatal("managed prewarm with storage failure unexpectedly succeeded")
	}
}

func TestManagedHookCaptureHintRequiresCaptureAndDesignatedWriter(t *testing.T) {
	f := newManagedCLIFixture(t, true)
	ctx := context.Background()
	db := f.openDB(t)
	cases := []struct {
		id      string
		mode    access.Mode
		writer  string
		capture bool
	}{
		{"capture-on", access.ReadWrite, f.subject, true},
		{"capture-off", access.ReadWrite, f.subject, false},
		{"read-only", access.ReadOnly, f.subject, true},
		{"non-writer", access.ReadWrite, "other-writer", true},
	}
	for _, tc := range cases {
		if _, err := db.SQL().ExecContext(ctx, `INSERT INTO sessions(id,agent_id,project,goal) VALUES(?,?,?,'capture hint fixture')`, tc.id, f.subject, f.project); err != nil {
			t.Fatal(err)
		}
		policy := f.policy(tc.id)
		policy.Mode = tc.mode
		policy.WriterID = tc.writer
		policy.Capture = tc.capture
		if err := db.Access().SavePolicy(ctx, policy); err != nil {
			t.Fatal(err)
		}
	}
	effective, err := access.Resolve(f.policy("capture-on"), access.RequestScope{})
	if err != nil {
		t.Fatal(err)
	}
	mem := memory.NewService(memory.Config{Store: db.Observations()})
	boundCtx := access.WithEffective(ctx, effective)
	if _, err := mem.Save(boundCtx, memory.SaveInput{
		Title: "capture hint fixture", Content: "synthetic-project capture hint fixture release checklist correction detail", Type: memory.TypeCorrection, Importance: 8,
	}); err != nil {
		t.Fatal(err)
	}
	for _, filler := range []string{"react hooks", "docker compose", "css grid", "git rebase", "tls certs"} {
		if _, err := mem.Save(boundCtx, memory.SaveInput{
			Title: filler, Content: "unrelated filler corpus entry about " + filler, Type: memory.TypeContext, Importance: 5,
		}); err != nil {
			t.Fatal(err)
		}
	}
	_ = db.Close()
	prompt := "we tried the capture hint fixture release checklist correction detail approach"
	for _, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			prebound := withTrustedHostBinding(ctx, trustedHostBinding{SessionID: tc.id})
			payload := fmt.Sprintf(`{"hook_event_name":"UserPromptSubmit","cwd":%q,"prompt":%q,"session_id":%q}`, f.root, prompt, tc.id)
			var callErr error
			out := captureStdout(t, func() {
				callErr = runHook(prebound, []string{"user-prompt", "--format", "json", "--payload", payload})
			})
			if callErr != nil {
				t.Fatalf("managed user-prompt: %v out=%s", callErr, out)
			}
			var res struct {
				SessionID string `json:"session_id"`
				Context   string `json:"context"`
			}
			if err := json.Unmarshal([]byte(out), &res); err != nil || res.SessionID != tc.id {
				t.Fatalf("managed prompt result=%+v err=%v raw=%s", res, err, out)
			}
			if !strings.Contains(res.Context, "capture hint fixture") {
				t.Fatalf("allowed recall missing for %s: %s", tc.id, res.Context)
			}
			wantHint := tc.id == "capture-on"
			if gotHint := strings.Contains(res.Context, "capture required"); gotHint != wantHint {
				t.Fatalf("%s capture hint=%v want %v context=%s", tc.id, gotHint, wantHint, res.Context)
			}
		})
	}

	independent := newManagedCLIFixture(t, false)
	var callErr error
	out := captureStdout(t, func() {
		callErr = runHook(context.Background(), []string{"user-prompt", "--format", "json", "--payload", fmt.Sprintf(`{"hook_event_name":"UserPromptSubmit","cwd":%q,"prompt":"we tried the independent capture hint path"}`, independent.root)})
	})
	if callErr != nil || !strings.Contains(out, "capture required") {
		t.Fatalf("independent capture hint changed: err=%v out=%s", callErr, out)
	}
}
