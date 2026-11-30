package experiment

import (
	"fmt"
	"time"
)

// Metrics records transcript counts for one host conversation.
type Metrics struct {
	Prompts       int
	Pushback      int
	Opens         int
	Searches      int
	NoteReads     int
	Mentioned     int
	InjectedChars int
}

// WindowedConversation carries the policy window that produced its metrics.
type WindowedConversation struct {
	Version   string
	StartedAt time.Time
	Conversation
}

// BuildWindow refuses to pool conversations from another policy or before the
// configured start. A mixed input is reported as a data problem, not a winner.
func BuildWindow(rows []WindowedConversation, version string, start time.Time) Report {
	var accepted []Conversation
	outside := 0
	for _, row := range rows {
		if row.Version != version || row.StartedAt.Before(start) {
			outside++
			continue
		}
		accepted = append(accepted, row.Conversation)
	}
	r := Build(accepted)
	if version == "" || start.IsZero() {
		r.Problems = append(r.Problems, "version and start are required for a comparable window")
	}
	if outside > 0 {
		r.Problems = append(r.Problems, fmt.Sprintf("%d conversations belong to another policy version or precede the start", outside))
	}
	if len(r.Problems) > 0 {
		r.Ready = false
		r.Verdict = "Experiment window is not comparable."
		r.Decision = "Do not select a winner."
	}
	return r
}
