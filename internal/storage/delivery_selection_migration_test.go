package storage

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/injection"
)

func TestDeliverySelectionMigrationPreservesUnconfirmedSelection(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy.db")
	raw := runtimeSQL(t, path)
	if _, err := raw.Exec("CREATE TABLE schema_migrations(version INTEGER PRIMARY KEY, applied_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP)"); err != nil {
		t.Fatal(err)
	}
	migrations, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations {
		if m.version < 16 {
			if err := applyMigration(ctx, raw, m); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tc := range []struct {
		id        string
		confirmed int
	}{{"unconfirmed", 0}, {"confirmed", 1}} {
		if _, err := raw.Exec(`INSERT INTO delivery_events(id,created_at,channel,displayed_ids,host_confirmed) VALUES(?,CURRENT_TIMESTAMP,'pre_tool','["one"]',?)`, tc.id, tc.confirmed); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for _, channel := range []injection.Channel{
		injection.ChannelPrewarm, injection.ChannelRecovery, injection.ChannelPromptHook,
		injection.ChannelPreTool, injection.ChannelPremortem, injection.ChannelContext,
	} {
		if _, err := raw.Exec(`INSERT INTO injections(id,kind,ref_id,channel,project,created_at) VALUES(?,'observation',?,?,'project',?)`,
			string(channel), string(channel), string(channel), now.Add(-time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	store := db.Injections()
	history, err := store.RecentRefIDs(ctx, injection.KindObservation, "project", now.Add(-injection.SuppressWindow), nil)
	if err != nil || len(history) != 6 {
		t.Fatalf("upgrade did not preserve injection history: %v, %v", history, err)
	}
	cooled := injection.Suppressed(ctx, store, injection.KindObservation, "project", now)
	if _, explicit := cooled[string(injection.ChannelContext)]; !explicit || len(cooled) != 1 {
		t.Fatalf("only the explicit context read should suppress after upgrade: %v", cooled)
	}
	for _, tc := range []struct{ id, displayed string }{{"unconfirmed", "[]"}, {"confirmed", `["one"]`}} {
		var selected, displayed string
		if err := db.SQL().QueryRow(`SELECT selected_ids,displayed_ids FROM delivery_events WHERE id=?`, tc.id).Scan(&selected, &displayed); err != nil {
			t.Fatal(err)
		}
		if selected != `["one"]` || displayed != tc.displayed {
			t.Errorf("%s: selected=%s displayed=%s", tc.id, selected, displayed)
		}
	}
}
