package storage

import (
	"context"
	"path/filepath"
	"testing"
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
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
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
