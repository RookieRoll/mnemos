package storage_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/polyxmedia/mnemos/internal/delivery"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func TestDeliveryEventsRemainUnconfirmedWithoutHostReceipt(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "delivery-confirmation.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	recorder := delivery.NewRecorder(db.Deliveries(), func() time.Time { return now })
	cases := []struct {
		channel string
		output  string
	}{
		{channel: "prompt_hook", output: "hook stdout returned local context"},
		{channel: "pre_tool", output: `{"hookSpecificOutput":{"additionalContext":"selected cue"}}`},
		{channel: "prewarm", output: "session-start block"},
		{channel: "recovery", output: "recovery block"},
	}
	for _, tc := range cases {
		t.Run(tc.channel, func(t *testing.T) {
			if err := recorder.Record(ctx, delivery.Decision{
				Channel:       tc.channel,
				HostSessionID: "host-session-present-is-not-a-receipt",
				SessionID:     "mnemos-session",
				CandidateIDs:  []string{"candidate-1"},
				SelectedIDs:   []string{"selected-1"},
			}, tc.output); err != nil {
				t.Fatal(err)
			}
		})
	}

	rows, err := db.SQL().Query(`SELECT channel,selected_ids,displayed_ids,chars,host_confirmed FROM delivery_events ORDER BY channel`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	want := make(map[string]string, len(cases))
	for _, tc := range cases {
		want[tc.channel] = tc.output
	}
	seen := 0
	for rows.Next() {
		var channel, selected, displayed string
		var chars, confirmed int
		if err := rows.Scan(&channel, &selected, &displayed, &chars, &confirmed); err != nil {
			t.Fatal(err)
		}
		output, exists := want[channel]
		if !exists {
			t.Fatalf("unexpected delivery event for channel %q", channel)
		}
		delete(want, channel)
		var displayedIDs, selectedIDs []string
		if err := json.Unmarshal([]byte(selected), &selectedIDs); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(displayed), &displayedIDs); err != nil {
			t.Fatal(err)
		}
		if len(displayedIDs) != 0 || len(selectedIDs) != 1 || selectedIDs[0] != "selected-1" {
			t.Errorf("%s selected=%v displayed=%v", channel, selectedIDs, displayedIDs)
		}
		if chars != utf8.RuneCountInString(output) {
			t.Errorf("%s chars = %d, want %d", channel, chars, utf8.RuneCountInString(output))
		}
		if confirmed != 0 {
			t.Errorf("%s claimed host confirmation from local output/session identity", channel)
		}
		seen++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if seen != len(cases) || len(want) != 0 {
		t.Fatalf("recorded %d events, missing channels %v", seen, want)
	}
}
