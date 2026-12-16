package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/continuity"
)

type r08ClientSpec struct {
	tag, subject, project, root, host string
	mode                              access.Mode
}

type r08Client struct {
	tag, subject, project, root string
	id, prewarm                 string
	ctx                         context.Context
}

type r08Harness struct {
	t       *testing.T
	f       managedCLIFixture
	base    context.Context
	managed bool
}

func newR08Harness(t *testing.T, managed bool) *r08Harness {
	t.Helper()
	return &r08Harness{t: t, f: newManagedCLIFixture(t, managed), base: context.Background(), managed: managed}
}

func (h *r08Harness) call(c r08Client, op string, fields map[string]any) (map[string]any, string, error) {
	h.t.Helper()
	m := map[string]any{"protocol_version": 1}
	for k, v := range fields {
		m[k] = v
	}
	if c.subject != "" {
		m["agent_id"] = c.subject
	}
	if c.root != "" {
		m["cwd"] = c.root
		m["workspace_root"] = c.root
	}
	if op != "open" && m["session_id"] == nil {
		m["session_id"] = c.id
	}
	raw, err := json.Marshal(m)
	if err != nil {
		h.t.Fatal(err)
	}
	var callErr error
	out := captureStdout(h.t, func() { callErr = runContinuity(c.ctx, []string{op, "--payload", string(raw)}) })
	var body map[string]any
	if err := json.Unmarshal([]byte(out), &body); err != nil {
		h.t.Fatalf("%s %s output not JSON: %q err=%v callErr=%v", c.tag, op, out, err, callErr)
	}
	return body, out, callErr
}

func (h *r08Harness) start(spec r08ClientSpec) r08Client {
	h.t.Helper()
	workspace, err := (continuity.LocalResolver{}).Resolve(h.base, spec.root, spec.root)
	if err != nil {
		h.t.Fatal(err)
	}
	c := r08Client{tag: spec.tag, subject: spec.subject, project: spec.project, root: spec.root, ctx: h.base}
	if h.managed {
		subject, project, host, mode := spec.subject, spec.project, spec.host, spec.mode
		provider := func(_ context.Context, sessionID string) (access.Policy, bool, error) {
			return access.Policy{
				Identity: access.Identity{HostID: "r08-host", SubjectID: subject, ProjectID: project, WorkspaceID: workspace.Key, HostInstance: host, SessionID: sessionID},
				Mode:     mode, WriterID: subject, Recall: true, Inject: true, Capture: false, Touch: false,
			}, true, nil
		}
		c.ctx = withTrustedHostBinding(h.base, trustedHostBinding{Policy: provider})
	}
	body, out, callErr := h.call(c, "open", map[string]any{
		"start_key": "r08-" + spec.tag, "harness_kind": "pi", "cwd": spec.root, "workspace_root": spec.root,
		"agent_id": spec.subject, "project": spec.project, "goal": "r08 task " + spec.tag,
	})
	if callErr != nil || body["status"] != "applied" {
		h.t.Fatalf("%s open failed: err=%v body=%v out=%s", spec.tag, callErr, body, out)
	}
	c.id, _ = body["session_id"].(string)
	c.prewarm, _ = body["prewarm"].(string)
	if c.id == "" {
		h.t.Fatalf("%s open returned no session id: %s", spec.tag, out)
	}
	if h.managed {
		c.ctx = withTrustedHostBinding(h.base, trustedHostBinding{SessionID: c.id})
	}
	return c
}

func (h *r08Harness) save(c, target r08Client, requestID string, rev int, visibility, task, summary string) (map[string]any, string, error) {
	h.t.Helper()
	return h.call(c, "checkpoint", map[string]any{
		"session_id": target.id, "action": "save", "expected_revision": rev, "request_id": requestID,
		"visibility": visibility, "payload": map[string]any{"task": task, "state": "active", "summary": summary},
	})
}

func (h *r08Harness) clear(c, target r08Client, requestID string, rev int) (map[string]any, string, error) {
	h.t.Helper()
	return h.call(c, "checkpoint", map[string]any{
		"session_id": target.id, "action": "clear", "expected_revision": rev, "request_id": requestID,
	})
}

func r08NoLeak(t *testing.T, out string, forbidden ...string) {
	t.Helper()
	for _, value := range forbidden {
		if value != "" && strings.Contains(out, value) {
			t.Errorf("response leaked %q: %s", value, out)
		}
	}
}

func r08ExpectStatus(t *testing.T, label string, body map[string]any, out string, callErr error, want string) {
	t.Helper()
	got, _ := body["status"].(string)
	if callErr != nil || got != want {
		t.Errorf("%s: err=%v body=%v out=%s", label, callErr, body, out)
	}
}

func r08ExpectUnavailable(t *testing.T, label string, body map[string]any, out string, callErr error, forbidden ...string) {
	t.Helper()
	code, _ := body["code"].(string)
	if callErr == nil || code != "unavailable" {
		t.Errorf("%s: err=%v body=%v out=%s", label, callErr, body, out)
	}
	r08NoLeak(t, out, forbidden...)
}

func r08ExpectDenied(t *testing.T, label string, body map[string]any, out string, callErr error) {
	t.Helper()
	code, _ := body["code"].(string)
	if callErr == nil || code != "denied" {
		t.Errorf("%s: err=%v body=%v out=%s", label, callErr, body, out)
	}
}

func TestManagedR08PrivateProgressIsolationAndOwnProgress(t *testing.T) {
	h := newR08Harness(t, true)
	root := h.f.root
	aSpec := r08ClientSpec{tag: "A", subject: "default", project: "P", root: root, host: "host-A", mode: access.ReadOnly}
	a := h.start(aSpec)
	if _, out, err := h.save(a, a, "r08-save-a", 0, "owner", "task-A", "body306-A"); err != nil {
		t.Fatalf("A save: %v %s", err, out)
	}

	bSpec := r08ClientSpec{tag: "B", subject: "default", project: "P", root: root, host: "host-B", mode: access.ReadOnly}
	b := h.start(bSpec)
	if b.id == a.id {
		t.Fatal("new task reused A session")
	}
	if strings.Contains(b.prewarm, a.id) || strings.Contains(b.prewarm, "body306-A") {
		t.Errorf("unauthorized B prewarm leaked A metadata/body: %s", b.prewarm)
	}
	body, out, err := h.call(b, "context", map[string]any{})
	r08ExpectStatus(t, "B default candidates", body, out, err, "none")
	r08NoLeak(t, out, a.id, "body306-A")

	body, out, err = h.call(b, "context", map[string]any{"source_session_id": a.id})
	r08ExpectUnavailable(t, "B explicit A", body, out, err, a.id, "body306-A")

	body, out, err = h.call(b, "context", map[string]any{"task": "task-B"})
	r08ExpectStatus(t, "B task filter", body, out, err, "none")

	if body, out, err = h.save(b, a, "r08-b-takeover", 1, "owner", "task-B", "hijack"); err == nil {
		t.Fatalf("B mutated A: %v %s", body, out)
	} else {
		r08ExpectDenied(t, "B mutate A", body, out, err)
	}
	if body, out, err = h.clear(b, a, "r08-b-clear", 1); err == nil {
		t.Fatalf("B cleared A: %v %s", body, out)
	} else {
		r08ExpectDenied(t, "B clear A", body, out, err)
	}

	// B's own progress remains available through exact own binding.
	if _, out, err = h.save(b, b, "r08-save-b", 0, "owner", "task-B", "body306-B"); err != nil {
		t.Fatalf("B save own: %v %s", err, out)
	}
	body, out, err = h.call(b, "context", map[string]any{"source_session_id": b.id})
	r08ExpectStatus(t, "B select own", body, out, err, "selected")
	if !strings.Contains(out, "body306-B") {
		t.Fatalf("B own body missing: %s", out)
	}
	body, out, err = h.call(b, "context", map[string]any{})
	r08ExpectStatus(t, "B own excluded from default candidates", body, out, err, "none")
	r08NoLeak(t, out, a.id, "body306-A")
	if _, out, err = h.clear(b, b, "r08-clear-b", 1); err != nil {
		t.Fatalf("B clear own: %v %s", err, out)
	}
	body, out, err = h.call(b, "context", map[string]any{"source_session_id": b.id})
	r08ExpectStatus(t, "B select own cleared", body, out, err, "cleared")
	r08NoLeak(t, out, "body306-B")

	// Same root, different project Q must not recover A's owner progress.
	q := h.start(r08ClientSpec{tag: "Q", subject: "default", project: "Q", root: root, host: "host-Q", mode: access.ReadOnly})
	if strings.Contains(q.prewarm, a.id) || strings.Contains(q.prewarm, "body306-A") {
		t.Errorf("cross-project Q prewarm leaked A metadata/body: %s", q.prewarm)
	}
	body, out, err = h.call(q, "context", map[string]any{})
	r08ExpectStatus(t, "Q default candidates", body, out, err, "none")
	r08NoLeak(t, out, a.id, "body306-A")
	body, out, err = h.call(q, "context", map[string]any{"source_session_id": a.id})
	r08ExpectUnavailable(t, "Q explicit A", body, out, err, a.id, "body306-A")
	if body, out, err = h.clear(q, a, "r08-q-clear", 1); err == nil {
		t.Fatalf("Q cleared A: %v %s", body, out)
	} else {
		r08ExpectDenied(t, "Q clear A", body, out, err)
	}

	// Same project P but different workspace root remains isolated.
	r := h.start(r08ClientSpec{tag: "R", subject: "default", project: "P", root: t.TempDir(), host: "host-R", mode: access.ReadOnly})
	body, out, err = h.call(r, "context", map[string]any{})
	r08ExpectStatus(t, "R default candidates", body, out, err, "none")
	body, out, err = h.call(r, "context", map[string]any{"source_session_id": a.id})
	r08ExpectUnavailable(t, "R explicit A", body, out, err, a.id, "body306-A")

	// Read-only subtask in the same project/workspace: no A access, but own progress works.
	c := h.start(r08ClientSpec{tag: "C", subject: "delegate", project: "P", root: root, host: "host-C", mode: access.ReadOnly})
	if strings.Contains(c.prewarm, a.id) || strings.Contains(c.prewarm, "body306-A") {
		t.Errorf("delegate C prewarm leaked A: %s", c.prewarm)
	}
	body, out, err = h.call(c, "context", map[string]any{})
	r08ExpectStatus(t, "C default candidates", body, out, err, "none")
	r08NoLeak(t, out, a.id, "body306-A")
	body, out, err = h.call(c, "context", map[string]any{"source_session_id": a.id})
	r08ExpectUnavailable(t, "C explicit A", body, out, err, a.id, "body306-A")
	if _, out, err = h.save(c, c, "r08-save-c", 0, "owner", "task-C", "body306-C"); err != nil {
		t.Fatalf("C save own: %v %s", err, out)
	}
	body, out, err = h.call(c, "context", map[string]any{"source_session_id": c.id})
	r08ExpectStatus(t, "C select own", body, out, err, "selected")
	if !strings.Contains(out, "body306-C") {
		t.Fatalf("C own body missing: %s", out)
	}
	if _, out, err = h.clear(c, c, "r08-clear-c", 1); err != nil {
		t.Fatalf("C clear own: %v %s", err, out)
	}
	body, out, err = h.call(c, "context", map[string]any{"source_session_id": c.id})
	r08ExpectStatus(t, "C select own cleared", body, out, err, "cleared")
	if body, out, err = h.clear(c, a, "r08-c-clear-a", 1); err == nil {
		t.Fatalf("C cleared A: %v %s", body, out)
	} else {
		r08ExpectDenied(t, "C clear A", body, out, err)
	}
}

func TestManagedR08ExplicitSameProjectSharing(t *testing.T) {
	h := newR08Harness(t, true)
	root := h.f.root
	a := h.start(r08ClientSpec{tag: "A", subject: "default", project: "P", root: root, host: "host-A", mode: access.ReadOnly})
	if _, out, err := h.save(a, a, "r08-share-save-a", 0, "owner", "task-A", "private306-A"); err != nil {
		t.Fatalf("A save: %v %s", err, out)
	}
	b := h.start(r08ClientSpec{tag: "B", subject: "default", project: "P", root: root, host: "host-B", mode: access.ReadOnly})
	c := h.start(r08ClientSpec{tag: "C", subject: "delegate", project: "P", root: root, host: "host-C", mode: access.ReadOnly})
	q := h.start(r08ClientSpec{tag: "Q", subject: "default", project: "Q", root: root, host: "host-Q", mode: access.ReadOnly})

	// A explicitly publishes the checkpoint for workspace readers in the same project.
	if _, out, err := h.save(a, a, "r08-share-publish", 1, "workspace", "task-shared", "shared306-A"); err != nil {
		t.Fatalf("A publish: %v %s", err, out)
	}
	for _, reader := range []struct {
		name string
		cl   r08Client
	}{{"B same-subject different-task/host", b}, {"C cross-subject delegate", c}} {
		body, out, err := h.call(reader.cl, "context", map[string]any{"source_session_id": a.id})
		r08ExpectStatus(t, reader.name+" shared explicit A", body, out, err, "selected")
		if !strings.Contains(out, "shared306-A") {
			t.Fatalf("%s missing shared body: %s", reader.name, out)
		}
	}
	// Authorized shared source is visible as a candidate in the same project/workspace.
	body, out, err := h.call(b, "context", map[string]any{})
	r08ExpectStatus(t, "B default shared candidate", body, out, err, "candidates")
	if !strings.Contains(out, a.id) {
		t.Fatalf("B default candidates missing authorized shared source: %s", out)
	}
	// Q is in another project on the same root: sharing does not cross the project boundary.
	body, out, err = h.call(q, "context", map[string]any{"source_session_id": a.id})
	r08ExpectUnavailable(t, "Q explicit shared A", body, out, err, a.id, "shared306-A")
	body, out, err = h.call(q, "context", map[string]any{})
	r08ExpectStatus(t, "Q default candidates", body, out, err, "none")
	r08NoLeak(t, out, a.id, "shared306-A")

	// Revoking workspace visibility hides the source and its metadata again.
	if _, out, err := h.save(a, a, "r08-share-revoke", 2, "owner", "task-A", "private306-A2"); err != nil {
		t.Fatalf("A revoke: %v %s", err, out)
	}
	for _, reader := range []struct {
		name string
		cl   r08Client
	}{{"B", b}, {"C", c}, {"Q", q}} {
		body, out, err := h.call(reader.cl, "context", map[string]any{"source_session_id": a.id})
		r08ExpectUnavailable(t, reader.name+" after revoke", body, out, err, a.id, "private306-A2", "shared306-A")
	}
	body, out, err = h.call(b, "context", map[string]any{})
	r08ExpectStatus(t, "B default after revoke", body, out, err, "none")
	r08NoLeak(t, out, a.id, "private306-A2", "shared306-A")
}

func TestUnmanagedR08LegacyVisibilityUnchanged(t *testing.T) {
	h := newR08Harness(t, false)
	root := h.f.root
	a := h.start(r08ClientSpec{tag: "A", subject: "default", project: "P", root: root})
	if _, out, err := h.save(a, a, "r08-legacy-save-a", 0, "owner", "task-A", "legacy306-A"); err != nil {
		t.Fatalf("legacy A save: %v %s", err, out)
	}
	b := h.start(r08ClientSpec{tag: "B", subject: "default", project: "P", root: root})
	body, out, err := h.call(b, "context", map[string]any{})
	r08ExpectStatus(t, "legacy B default candidates", body, out, err, "candidates")
	if !strings.Contains(out, a.id) || !strings.Contains(out, "legacy306-A") {
		t.Fatalf("legacy same-subject default candidate changed: %s", out)
	}
	body, out, err = h.call(b, "context", map[string]any{"source_session_id": a.id})
	r08ExpectStatus(t, "legacy B explicit A", body, out, err, "selected")
	if !strings.Contains(out, "legacy306-A") {
		t.Fatalf("legacy explicit source changed: %s", out)
	}
	// The non-managed legacy rule is workspace+subject based and remains unchanged across project labels.
	q := h.start(r08ClientSpec{tag: "Q", subject: "default", project: "Q", root: root})
	body, out, err = h.call(q, "context", map[string]any{"source_session_id": a.id})
	r08ExpectStatus(t, "legacy Q explicit A", body, out, err, "selected")
	if !strings.Contains(out, "legacy306-A") {
		t.Fatalf("legacy cross-project behavior changed: %s", out)
	}
	c := h.start(r08ClientSpec{tag: "C", subject: "delegate", project: "P", root: root})
	body, out, err = h.call(c, "context", map[string]any{"source_session_id": a.id})
	r08ExpectUnavailable(t, "legacy C explicit A", body, out, err, a.id, "legacy306-A")
}
