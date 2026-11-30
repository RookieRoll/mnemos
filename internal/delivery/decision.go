// Package delivery records the distinction between candidates, displayed
// context and confirmation that a host received that context.
package delivery

import (
	"context"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/oklog/ulid/v2"
)

// Decision describes one final, budgeted output. IDs name selected entries,
// whether they are body excerpts or title-only navigation entries. A
// confirmation flag is intentionally absent: callers cannot infer host receipt
// from preparing or writing a hook response.
type Decision struct {
	ID            string
	CreatedAt     time.Time
	Channel       string
	HostSessionID string
	SessionID     string
	AgentID       string
	Project       string
	Arm           string
	PolicyVersion string
	CandidateIDs  []string
	DisplayedIDs  []string
	Chars         int
	Input         *RawInput
}

// RawInput is retained only when a caller explicitly enables its kind.
type RawInput struct {
	Kind      string
	Content   string
	Retention time.Duration
	ExpiresAt time.Time
}

// Store persists one delivery decision. Defined where it is consumed.
type Store interface {
	RecordDecision(context.Context, Decision) error
}

// Recorder stamps and writes decisions; a nil recorder is a no-op.
type Recorder struct {
	store Store
	clock func() time.Time
}

// NewRecorder creates a best-effort decision recorder.
func NewRecorder(store Store, clock func() time.Time) *Recorder {
	if clock == nil {
		clock = time.Now
	}
	return &Recorder{store: store, clock: clock}
}

// Record validates a final output and writes its decision. Callers may
// ignore errors because measurement must not prevent context delivery.
func (r *Recorder) Record(ctx context.Context, event Decision, output string) error {
	if r == nil || r.store == nil {
		return nil
	}
	if event.Channel == "" {
		return fmt.Errorf("delivery: channel is required")
	}
	event.ID = ulid.Make().String()
	event.CreatedAt = r.clock().UTC()
	event.CandidateIDs = unique(event.CandidateIDs)
	event.DisplayedIDs = unique(event.DisplayedIDs)
	event.Chars = utf8.RuneCountInString(output)
	if event.Input != nil {
		if event.Input.Kind != "prompt" && event.Input.Kind != "command" && event.Input.Kind != "path" {
			return fmt.Errorf("delivery: invalid raw input kind %q", event.Input.Kind)
		}
		if event.Input.Retention <= 0 {
			return fmt.Errorf("delivery: raw input retention must be positive")
		}
		event.Input.ExpiresAt = event.CreatedAt.Add(event.Input.Retention)
	}
	return r.store.RecordDecision(ctx, event)
}

func unique(ids []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}
