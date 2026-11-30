package experiment

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func fixtureWindow() ([]WindowedConversation, time.Time) {
	start := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	var rows []WindowedConversation
	for _, arm := range []string{ArmPush, ArmIndex} {
		for i := 0; i < 40; i++ {
			rows = append(rows, WindowedConversation{Version: "v1", StartedAt: start.Add(time.Minute), Conversation: Conversation{
				HostID: arm + string(rune('A'+i)), Arm: arm, Found: true,
				Metrics: Metrics{Prompts: 10, Mentioned: 1}, Delivery: Delivery{PromptEvents: 10, Chars: 100},
			}})
		}
	}
	return rows, start
}

func TestBuildWindowThresholdCoverageAndVersion(t *testing.T) {
	rows, start := fixtureWindow()
	baseline := BuildWindow(rows, "v1", start)
	if !baseline.Ready || len(baseline.Problems) != 0 {
		t.Fatalf("baseline: %+v", baseline)
	}
	if again := BuildWindow(rows, "v1", start); !reflect.DeepEqual(baseline, again) {
		t.Fatal("same input produced a different report")
	}
	tests := []struct {
		name string
		edit func([]WindowedConversation) []WindowedConversation
		want string
	}{
		{"sample size", func(r []WindowedConversation) []WindowedConversation { return append(r[:39:39], r[40:]...) }, "40 and 400"},
		{"hook coverage", func(r []WindowedConversation) []WindowedConversation {
			for i := 0; i < 40; i++ {
				r[i].Delivery.PromptEvents = 7
			}
			return r
		}, "70%"},
		{"policy version", func(r []WindowedConversation) []WindowedConversation { r[0].Version = "v2"; return r }, "another policy version"},
		{"before start", func(r []WindowedConversation) []WindowedConversation {
			r[0].StartedAt = start.Add(-time.Second)
			return r
		}, "precede the start"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			modified := tc.edit(append([]WindowedConversation(nil), rows...))
			r := BuildWindow(modified, "v1", start)
			if r.Ready || !strings.Contains(r.Verdict+" "+strings.Join(r.Problems, " "), tc.want) {
				t.Fatalf("expected blocked report containing %q: %+v", tc.want, r)
			}
		})
	}
}

func TestSampleBlindAndRepeatable(t *testing.T) {
	events := []Event{{ID: "e1", Channel: "prompt_hook", Project: "p", Query: "how", Candidates: []Scored{{ID: "m1"}}, Injected: []string{"m1"}}}
	texts := map[string]MemoryText{"m1": {Title: "Title", Content: "Body", Project: "p"}}
	a, b := Sample(events, texts, 1, 42), Sample(events, texts, 1, 42)
	if !reflect.DeepEqual(a, b) || len(a) != 1 || a[0].Relevant != nil {
		t.Fatalf("sample not repeatable or blind: %+v", a)
	}
}
