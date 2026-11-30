package storage_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/delivery"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func TestOptedRawInputRetentionAndPrunePreserveStatistics(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "delivery.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	recorder := delivery.NewRecorder(db.Deliveries(), func() time.Time { return now })
	for _, kind := range []string{"prompt", "command", "path"} {
		if err := recorder.Record(ctx, delivery.Decision{Channel: "test", Input: &delivery.RawInput{Kind: kind, Content: "private " + kind, Retention: time.Hour}}, "output"); err != nil {
			t.Fatal(err)
		}
	}
	if err := recorder.Record(ctx, delivery.Decision{Channel: "test"}, "ordinary"); err != nil {
		t.Fatal(err)
	}
	count := func(table string) int {
		t.Helper()
		var n int
		if err := db.SQL().QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if count("experiment_inputs") != 3 || count("delivery_events") != 4 {
		t.Fatalf("input=%d events=%d", count("experiment_inputs"), count("delivery_events"))
	}
	var expiry time.Time
	if err := db.SQL().QueryRow(`SELECT expires_at FROM experiment_inputs LIMIT 1`).Scan(&expiry); err != nil || !expiry.Equal(now.Add(time.Hour)) {
		t.Fatalf("expiry %s: %v", expiry, err)
	}
	if n, err := db.PruneExperimentInputs(ctx, now.Add(30*time.Minute)); err != nil || n != 0 {
		t.Fatalf("early prune %d %v", n, err)
	}
	if n, err := db.PruneExperimentInputs(ctx, now.Add(time.Hour)); err != nil || n != 3 {
		t.Fatalf("expiry prune %d %v", n, err)
	}
	if count("experiment_inputs") != 0 || count("delivery_events") != 4 {
		t.Fatal("prune removed statistics or retained raw content")
	}
	if err := recorder.Record(ctx, delivery.Decision{Channel: "test", Input: &delivery.RawInput{Kind: "unknown", Content: "x", Retention: time.Hour}}, "output"); err == nil || count("delivery_events") != 4 {
		t.Fatalf("invalid kind wrote decision: %v", err)
	}
}
