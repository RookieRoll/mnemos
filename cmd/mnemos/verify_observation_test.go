package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/polyxmedia/mnemos/internal/memory"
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
	args := []string{"verify", "observation", "--observation-id", id, "--project", "proj",
		"--reviewer", "reviewer-1", "--decision", "approve", "--reason", "reviewed",
		"--evidence-ref", "review-log:7", "--event-key", "cli-approve-1", "--expected-revision", "0"}
	var stderr bytes.Buffer
	code := 0
	captured := captureStdout(t, func() { code = dispatch(ctx, args, io.Discard, &stderr) })
	if code != exitSuccess {
		t.Fatalf("verify observation exit=%d stderr=%s", code, stderr.String())
	}
	var result memory.VerifyResult
	if err := json.Unmarshal([]byte(captured), &result); err != nil {
		t.Fatalf("decode CLI output: %v %s", err, captured)
	}
	if result.Event == nil || result.Event.Revision != 1 || result.Event.Decision != memory.VerificationApprove ||
		result.Replayed || result.VerificationStatus != memory.VerificationStatusApproved || result.VerifiedBy != "reviewer-1" {
		t.Fatalf("CLI verification result=%+v", result)
	}
	// Same key/payload replay returns the same event without a new revision.
	stderr.Reset()
	captured = captureStdout(t, func() { code = dispatch(ctx, args, io.Discard, &stderr) })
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
	if code := dispatch(ctx, aliasArgs, io.Discard, &stderr); code != exitFailure ||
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
