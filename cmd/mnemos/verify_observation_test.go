package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/session"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func TestVerifyObservationCLIRestrictedEntryIdempotencyAndAuth(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "verify-cli.db")
	body := fmt.Sprintf("[storage]\npath = %q\n[embedding]\nprovider = \"none\"\n[verification]\nenabled = true\n[verification.reviewers]\nproj = [\"reviewer-1\"]\n", dbPath)
	_, ctx := selectedConfig(t, body)
	d, err := loadDeps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := d.mem.Save(ctx, memory.SaveInput{
		AgentID: "bot-a", Project: "proj", Title: "CLI verify target",
		Content: "CLI verify target body", Type: memory.TypePattern, Importance: 6,
	})
	d.close()
	if err != nil {
		t.Fatal(err)
	}
	id := saved.Observation.ID
	// The restricted entry needs a trusted host-bound identity. Missing host
	// binding is denied before any request reviewer_id can be used.
	args := []string{"verify", "observation", "--observation-id", id, "--project", "proj",
		"--decision", "approve", "--reason", "reviewed",
		"--evidence-ref", "review-log:7", "--event-key", "cli-approve-1", "--expected-revision", "0"}
	var stderr bytes.Buffer
	if code := dispatch(ctx, args, io.Discard, &stderr); code != exitFailure ||
		!strings.Contains(stderr.String(), "unauthorized") && !strings.Contains(stderr.String(), "denied") {
		t.Fatalf("unbound verify exit=%d stderr=%s", code, stderr.String())
	}
	// --reviewer can only confirm the host identity, never supply or override it.
	reviewCtx := access.WithFixedScope(ctx, "reviewer-1", "proj")
	spoofArgs := append([]string{}, args...)
	spoofArgs = append(spoofArgs, "--reviewer", "not-allowed")
	stderr.Reset()
	if code := dispatch(reviewCtx, spoofArgs, io.Discard, &stderr); code != exitFailure ||
		!strings.Contains(stderr.String(), "unauthorized") {
		t.Fatalf("mismatched reviewer exit=%d stderr=%s", code, stderr.String())
	}
	args = append(args, "--reviewer", "reviewer-1")
	var stderr2 bytes.Buffer
	code := 0
	captured := captureStdout(t, func() { code = dispatch(reviewCtx, args, io.Discard, &stderr2) })
	if code != exitSuccess {
		t.Fatalf("verify observation exit=%d stderr=%s", code, stderr2.String())
	}
	if strings.Contains(captured, "CLI verify target body") || strings.Contains(captured, `"CLI verify target"`) {
		t.Fatalf("minimal receipt leaked target content: %s", captured)
	}
	var result memory.VerifyResult
	if err := json.Unmarshal([]byte(captured), &result); err != nil {
		t.Fatalf("decode CLI output: %v %s", err, captured)
	}
	if result.Event == nil || result.Event.Revision != 1 || result.Event.Decision != memory.VerificationApprove ||
		!result.Event.Trusted || result.Replayed || result.ObservationID != id ||
		result.VerificationStatus != memory.VerificationStatusApproved || result.VerifiedBy != "reviewer-1" {
		t.Fatalf("CLI verification result=%+v", result)
	}
	// Same key/payload replay returns the same event without a new revision.
	stderr.Reset()
	captured = captureStdout(t, func() { code = dispatch(reviewCtx, args, io.Discard, &stderr) })
	if code != exitSuccess {
		t.Fatalf("verify replay exit=%d stderr=%s", code, stderr.String())
	}
	var replay memory.VerifyResult
	if err := json.Unmarshal([]byte(captured), &replay); err != nil || !replay.Replayed || replay.Event.ID != result.Event.ID || replay.Event.Revision != 1 {
		t.Fatalf("CLI replay=%+v err=%v", replay, err)
	}
	// Verify-obs alias works and unauthorized reviewer fails closed.
	aliasArgs := []string{"verify-obs", "--observation-id", id, "--project", "proj",
		"--reviewer", "not-allowed", "--decision", "revoke", "--event-key", "cli-unauth", "--expected-revision", "1"}
	stderr.Reset()
	if code := dispatch(reviewCtx, aliasArgs, io.Discard, &stderr); code != exitFailure ||
		!strings.Contains(stderr.String(), "unauthorized") {
		t.Fatalf("unauthorized verify exit=%d stderr=%s", code, stderr.String())
	}
	// Existing verify tree still owns unknown subcommands and reports observation in its usage.
	stderr.Reset()
	if code := dispatch(ctx, []string{"verify", "teleport"}, io.Discard, &stderr); code != exitUsage || !strings.Contains(stderr.String(), "unknown verify subcommand") {
		t.Fatalf("verify unknown subcommand exit=%d stderr=%s", code, stderr.String())
	}
	stderr.Reset()
	if code := dispatch(ctx, []string{"verify"}, io.Discard, &stderr); code != exitUsage || !strings.Contains(stderr.String(), "observation") {
		t.Fatalf("verify usage missing observation exit=%d stderr=%s", code, stderr.String())
	}
}

func TestVerifyObservationCLIManagedTrustedHostBindingSuccessPath(t *testing.T) {
	// Managed mode without a trusted host binding fails closed before opening storage.
	missing := newManagedCLIFixture(t, true)
	cfgBody := fmt.Sprintf("[storage]\npath = %q\n[embedding]\nprovider = \"none\"\n[access]\nmanaged = true\nmode = \"read_write\"\nwriter_id = \"default\"\nrecall = true\ninject = true\ncapture = true\ntouch = true\n[verification]\nenabled = true\n[verification.reviewers]\nsynthetic-project = [\"default\"]\n", missing.dbPath)
	if err := os.WriteFile(missing.configPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	if code := dispatch(context.Background(), []string{"verify-obs", "--observation-id", "x", "--project", missing.project, "--decision", "approve", "--event-key", "missing"}, io.Discard, &stderr); code != exitFailure ||
		!strings.Contains(stderr.String(), "trusted host binding required") {
		t.Fatalf("managed unbound verify exit=%d stderr=%s", code, stderr.String())
	}
	if _, err := os.Stat(missing.dbPath); !os.IsNotExist(err) {
		t.Fatalf("managed unbound verify touched storage: %v", err)
	}

	// Actual restricted entry success path: managed prebound host session policy
	// supplies reviewer identity; --reviewer is only a consistency check.
	f := newManagedCLIFixture(t, true)
	if err := os.WriteFile(f.configPath, []byte(fmt.Sprintf("[storage]\npath = %q\n[embedding]\nprovider = \"none\"\n[access]\nmanaged = true\nmode = \"read_write\"\nwriter_id = \"default\"\nrecall = true\ninject = true\ncapture = true\ntouch = true\n[verification]\nenabled = true\n[verification.reviewers]\nsynthetic-project = [\"default\"]\n", f.dbPath)), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := storage.Open(context.Background(), f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	sessions := session.NewService(session.Config{Store: db.Sessions()})
	sess, err := sessions.OpenManaged(context.Background(), session.OpenInput{AgentID: f.subject, Project: f.project, Goal: "verify host"}, func(_ context.Context, mb session.ManagedBinding) (access.Policy, error) {
		return f.policy(mb.SessionID), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	target, err := memory.NewService(memory.Config{Store: db.Observations()}).Save(context.Background(), memory.SaveInput{
		AgentID: "bot-a", Project: f.project, Title: "managed verify target",
		Content: "managed verify secret body", Type: memory.TypePattern, Importance: 7,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	hostCtx := withTrustedHostBinding(context.Background(), trustedHostBinding{SessionID: sess.ID})
	args := []string{"verify", "observation", "--observation-id", target.Observation.ID,
		"--project", f.project, "--decision", "approve", "--event-key", "managed-approve",
		"--expected-revision", "0"}
	var runErr bytes.Buffer
	var code int
	out := captureStdout(t, func() { code = dispatch(hostCtx, args, io.Discard, &runErr) })
	if code != exitSuccess {
		t.Fatalf("managed verify exit=%d stderr=%s", code, runErr.String())
	}
	if strings.Contains(out, "managed verify secret body") || strings.Contains(out, "managed verify target") {
		t.Fatalf("managed verify receipt leaked target content: %s", out)
	}
	var result memory.VerifyResult
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatalf("decode managed verify output: %v %s", err, out)
	}
	if result.Event == nil || result.Event.ReviewerID != f.subject || !result.Event.Trusted ||
		result.ObservationID != target.Observation.ID || result.VerificationStatus != memory.VerificationStatusApproved ||
		result.VerifiedBy != f.subject {
		t.Fatalf("managed trusted binding result=%+v", result)
	}
	// Flag mismatch with bound identity is denied.
	runErr.Reset()
	if code := dispatch(hostCtx, []string{"verify-obs", "--observation-id", target.Observation.ID,
		"--project", f.project, "--reviewer", "someone-else", "--decision", "revoke",
		"--event-key", "managed-mismatch", "--expected-revision", "1"}, io.Discard, &runErr); code != exitFailure ||
		!strings.Contains(runErr.String(), "unauthorized") {
		t.Fatalf("managed reviewer mismatch exit=%d stderr=%s", code, runErr.String())
	}
}
