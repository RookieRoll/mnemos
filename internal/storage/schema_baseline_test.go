package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These fixtures pin the two incompatible migration histories before any new
// migration is added. Upstream 0001-0005 are byte-identical to this fork; the
// four later upstream files are copied from polyxmedia/mnemos@2c126aa.
func TestSchemaBaselineSamples(t *testing.T) {
	ctx := context.Background()
	local, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name          string
		upstream      bool
		maxVersion    int
		schemaSHA256  string
		present       map[string][]string
		absentTables  []string
		absentColumns map[string][]string
	}{
		{
			name: "fork version 0012", maxVersion: 12,
			schemaSHA256: "2e9654473e07362ce02181be52c58a3b499d5b8d6af847cbe9ee03b9fa981f08",
			present: map[string][]string{
				"observations":                {"pinned", "topic_key"},
				"sessions":                    {"host_session_id"},
				"session_continuity_bindings": {},
				"session_checkpoints":         {},
				"observation_near_dups":       {},
			},
			absentColumns: map[string][]string{
				"sessions": {"retrieval_arm"},
			},
			absentTables: []string{"native_docs", "observation_cues", "retrieval_events"},
		},
		{
			name: "upstream version 0009", upstream: true, maxVersion: 9,
			schemaSHA256: "46ffd9e16bffd779d25911d32473f074d124fbe8e0422dfcb950fa1a18464287",
			present: map[string][]string{
				"sessions":         {"host_session_id", "retrieval_arm"},
				"native_docs":      {"root", "project", "body"},
				"observation_cues": {"observation_id", "cue"},
				"retrieval_events": {"channel", "candidates", "injected"},
			},
			absentColumns: map[string][]string{
				"observations": {"pinned", "topic_key"},
			},
			absentTables: []string{"session_continuity_bindings", "session_checkpoints"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sample.db")
			db := runtimeSQL(t, path)
			if tc.upstream {
				for _, m := range local {
					if m.version > 5 {
						break
					}
					applyBaselineSQL(t, db, m.version, m.sql)
				}
				for version := 6; version <= tc.maxVersion; version++ {
					files, err := filepath.Glob(filepath.Join("testdata", "upstream_2c126aa", migrationGlob(version)))
					if err != nil || len(files) != 1 {
						t.Fatalf("upstream %04d fixture: %v, %v", version, files, err)
					}
					body, err := os.ReadFile(files[0])
					if err != nil {
						t.Fatal(err)
					}
					applyBaselineSQL(t, db, version, string(body))
				}
			} else {
				if err := ensureMigrationLedger(ctx, db); err != nil {
					t.Fatal(err)
				}
				for _, m := range local {
					if m.version > tc.maxVersion {
						break
					}
					if err := applyMigration(ctx, db, m); err != nil {
						t.Fatalf("fork version %04d: %v", m.version, err)
					}
				}
			}
			var count, latest int
			if err := db.QueryRow(`SELECT count(*),max(version) FROM schema_migrations`).Scan(&count, &latest); err != nil || count != tc.maxVersion || latest != tc.maxVersion {
				t.Fatalf("ledger count=%d latest=%d err=%v", count, latest, err)
			}
			for table, columns := range tc.present {
				checkBaselineTable(t, db, table, columns, true)
			}
			for _, table := range tc.absentTables {
				checkBaselineTable(t, db, table, nil, false)
			}
			for table, columns := range tc.absentColumns {
				checkBaselineColumns(t, db, table, columns, false)
			}
			got := baselineSchemaHash(t, db)
			if tc.schemaSHA256 != got {
				t.Errorf("schema digest=%s, want %s", got, tc.schemaSHA256)
			}
			if !tc.upstream {
				// Turn the empty fork sample into an existing 0012 database.
				// A later Open must preserve a legacy observation while upgrading it.
				if _, err := db.Exec(`INSERT INTO observations(id,agent_id,title,content,obs_type) VALUES('baseline','default','baseline','kept','pattern')`); err != nil {
					t.Fatal(err)
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				upgraded, err := Open(ctx, path)
				if err != nil {
					t.Fatalf("open existing fork database: %v", err)
				}
				defer upgraded.Close()
				var content string
				if err := upgraded.SQL().QueryRow(`SELECT content FROM observations WHERE id='baseline'`).Scan(&content); err != nil || content != "kept" {
					t.Fatalf("legacy observation content=%q err=%v", content, err)
				}
			}
		})
	}
	for version, upstreamName := range map[int]string{
		7: "session_retrieval_arm", 8: "native_docs", 9: "cues_and_retrieval_events",
	} {
		var forkName string
		for _, m := range local {
			if m.version == version {
				forkName = m.name
			}
		}
		if forkName == "" || forkName == upstreamName {
			t.Fatalf("migration %04d collision not pinned: fork=%q upstream=%q", version, forkName, upstreamName)
		}
	}
}

func TestAdoptedMigrationsUpgradeExistingForkConcurrently(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "existing-fork-0012.db")
	old := runtimeSQL(t, path)
	if err := ensureMigrationLedger(ctx, old); err != nil {
		t.Fatal(err)
	}
	all, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range all {
		if m.version > 12 {
			break
		}
		if err := applyMigration(ctx, old, m); err != nil {
			t.Fatalf("build 0012 fixture: %v", err)
		}
	}
	if _, err := old.Exec(`INSERT INTO observations(id,agent_id,title,content,obs_type) VALUES('before-upgrade','default','kept','old content','pattern')`); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	const clients = 4
	type result struct {
		db  *DB
		err error
	}
	results := make(chan result, clients)
	gate := make(chan struct{})
	for range clients {
		go func() {
			<-gate
			openCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			db, err := Open(openCtx, path)
			results <- result{db, err}
		}()
	}
	close(gate)
	for range clients {
		got := <-results
		if got.err != nil {
			t.Errorf("concurrent upgrade: %v", got.err)
			continue
		}
		if err := got.db.Close(); err != nil {
			t.Error(err)
		}
	}
	if t.Failed() {
		return
	}
	for range 2 {
		db, err := Open(ctx, path)
		if err != nil {
			t.Fatalf("repeat startup: %v", err)
		}
		var count, latest int
		if err := db.SQL().QueryRow(`SELECT count(*),max(version) FROM schema_migrations`).Scan(&count, &latest); err != nil || count != 16 || latest != 16 {
			t.Errorf("ledger count=%d latest=%d err=%v", count, latest, err)
		}
		var content string
		if err := db.SQL().QueryRow(`SELECT content FROM observations WHERE id='before-upgrade'`).Scan(&content); err != nil || content != "old content" {
			t.Errorf("legacy observation=%q err=%v", content, err)
		}
		for _, table := range []string{"observation_cues", "native_docs", "delivery_events", "experiment_assignments", "experiment_inputs"} {
			checkBaselineTable(t, db.SQL(), table, nil, true)
		}
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}
}

func baselineSchemaHash(t *testing.T, db *sql.DB) string {
	t.Helper()
	rows, err := db.Query(`SELECT type,name,tbl_name,COALESCE(sql,'') FROM sqlite_master WHERE name NOT LIKE 'sqlite_%' ORDER BY type,name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var kind, name, table, statement string
		if err := rows.Scan(&kind, &name, &table, &statement); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, strings.Join([]string{kind, name, table, statement}, "\t"))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])
}

func migrationGlob(version int) string {
	return fmt.Sprintf("%04d_*.sql", version)
}

func applyBaselineSQL(t *testing.T, db *sql.DB, version int, body string) {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(body); err != nil {
		t.Fatalf("baseline migration %04d: %v", version, err)
	}
	if _, err := tx.Exec(`INSERT INTO schema_migrations(version) VALUES(?)`, version); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func checkBaselineTable(t *testing.T, db *sql.DB, table string, columns []string, present bool) {
	t.Helper()
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if (count == 1) != present {
		t.Errorf("table %s present=%v, want %v", table, count == 1, present)
		return
	}
	if count == 0 {
		return
	}
	checkBaselineColumns(t, db, table, columns, present)
}

func checkBaselineColumns(t *testing.T, db *sql.DB, table string, columns []string, present bool) {
	t.Helper()
	for _, column := range columns {
		var exists bool
		if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info(?) WHERE name=?)`, table, column).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if exists != present {
			t.Errorf("column %s.%s present=%v, want %v", table, column, exists, present)
		}
	}
}
