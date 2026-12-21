package storage

import (
	"context"
	"database/sql"
	"strings"
	"testing"
)

func TestSQLiteVerificationMigrationUpgradeRollbackAndIndexes(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir() + "/verification-upgrade.db"
	raw := runtimeSQL(t, path)
	if err := ensureMigrationLedger(ctx, raw); err != nil {
		t.Fatal(err)
	}
	all, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	var pending migration
	for _, m := range all {
		if m.version <= 18 {
			if err := applyMigration(ctx, raw, m); err != nil {
				t.Fatalf("apply pre-0019 %04d: %v", m.version, err)
			}
		}
		if m.version == 19 {
			pending = m
		}
	}
	if pending.version != 19 || pending.name != "observation_verifications" {
		t.Fatalf("missing 0019 migration: %+v", pending)
	}
	// A failed 0019 DDL transaction must roll back both table and ledger rows.
	bad := pending
	bad.sql = "CREATE TABLE rollback_verification(id INTEGER); INSERT INTO missing_verification_table VALUES(1);"
	if err := applyMigration(ctx, raw, bad); err == nil {
		t.Fatal("expected bad 0019 migration failure")
	}
	var n int
	if err := raw.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('rollback_verification','observation_verifications')`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("failed migration leaked tables=%d err=%v", n, err)
	}
	if err := raw.QueryRow(`SELECT count(*) FROM schema_migrations WHERE version=19`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("failed migration leaked ledger row=%d err=%v", n, err)
	}
	if _, err := raw.Exec(`INSERT INTO observations(id,agent_id,project,title,content,obs_type,content_hash) VALUES('legacy-ver','bot-a','proj','legacy title','legacy body','pattern','legacy-hash')`); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("upgrade 0018->0019: %v", err)
	}
	var count, latest int
	if err := db.SQL().QueryRow(`SELECT count(*),max(version) FROM schema_migrations`).Scan(&count, &latest); err != nil || count != 19 || latest != 19 {
		t.Fatalf("ledger count=%d latest=%d err=%v", count, latest, err)
	}
	var content string
	if err := db.SQL().QueryRow(`SELECT content FROM observations WHERE id='legacy-ver'`).Scan(&content); err != nil || content != "legacy body" {
		t.Fatalf("legacy observation changed: %q err=%v", content, err)
	}
	required := []string{"id", "observation_id", "project", "author_id", "reviewer_id", "content_hash", "decision", "reason", "evidence_ref", "event_key", "payload_hash", "created_at", "revision"}
	for _, col := range required {
		var exists bool
		if err := db.SQL().QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('observation_verifications') WHERE name=?)`, col).Scan(&exists); err != nil || !exists {
			t.Fatalf("missing column %s err=%v", col, err)
		}
	}
	rows, err := db.SQL().Query(`SELECT name, sql FROM sqlite_master WHERE type='index' AND tbl_name='observation_verifications' AND sql IS NOT NULL ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	var indexes []string
	for rows.Next() {
		var name, def string
		if err := rows.Scan(&name, &def); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(strings.ToUpper(strings.TrimSpace(def)), "CREATE UNIQUE INDEX") {
			t.Fatalf("verification index not unique: %s %s", name, def)
		}
		indexes = append(indexes, name)
	}
	_ = rows.Close()
	if len(indexes) != 2 || indexes[0] != "idx_observation_verifications_event_key" || indexes[1] != "idx_observation_verifications_revision" {
		t.Fatalf("verification indexes=%v want exactly 2 unique indexes", indexes)
	}
	checkCols := func(index string, want ...string) {
		t.Helper()
		ir, err := db.SQL().Query(`SELECT name FROM pragma_index_info(?) ORDER BY seqno`, index)
		if err != nil {
			t.Fatal(err)
		}
		defer ir.Close()
		var got []string
		for ir.Next() {
			var name string
			if err := ir.Scan(&name); err != nil {
				t.Fatal(err)
			}
			got = append(got, name)
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("index %s columns=%v want %v", index, got, want)
		}
	}
	checkCols("idx_observation_verifications_event_key", "project", "reviewer_id", "event_key")
	checkCols("idx_observation_verifications_revision", "observation_id", "revision")
	_ = db.Close()
	for i := 0; i < 2; i++ {
		again, err := Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		if err := again.SQL().QueryRow(`SELECT count(*),max(version) FROM schema_migrations`).Scan(&count, &latest); err != nil || count != 19 || latest != 19 {
			t.Fatalf("repeat Open ledger count=%d latest=%d err=%v", count, latest, err)
		}
		_ = again.Close()
	}
}

func TestPGVerificationMigrationUpgradeRollbackAndIndexes(t *testing.T) {
	ctx := context.Background()
	dsn := pgTestDSN(t)
	schema, schemaDSN, admin := pgOpenSchema(t)
	raw, err := sql.Open("pgx", schemaDSN)
	if err != nil {
		t.Fatal(err)
	}
	if err := ensurePGLedger(ctx, raw); err != nil {
		t.Fatal(err)
	}
	migrations, err := loadPGMigrations()
	if err != nil {
		t.Fatal(err)
	}
	if len(migrations) != 2 || migrations[0].version != 1 || migrations[1].version != 2 || migrations[1].name != "observation_verifications" {
		t.Fatalf("PG migrations=%+v want baseline + 0002_observation_verifications", migrations)
	}
	// Failed 0002 transaction rolls back table and ledger row together.
	bad := pgMigration{version: 2, name: "bad_verification", checksum: "x", sql: "CREATE TABLE rollback_verification(id INTEGER); CREATE TABLE broken("}
	if err := applyPGMigration(ctx, raw, bad); err == nil {
		t.Fatal("expected bad 0002 migration failure")
	}
	var reg sql.NullString
	if err := raw.QueryRowContext(ctx, `SELECT to_regclass('rollback_verification')::text`).Scan(&reg); err != nil || reg.Valid {
		t.Fatalf("failed PG migration leaked table: %v err=%v", reg, err)
	}
	var ledger int
	if err := raw.QueryRowContext(ctx, `SELECT count(*) FROM pg_schema_migrations`).Scan(&ledger); err != nil || ledger != 0 {
		t.Fatalf("failed PG migration ledger count=%d err=%v", ledger, err)
	}
	// Apply only the unchanged baseline, seed a legacy row, then upgrade.
	if err := applyPGMigration(ctx, raw, migrations[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, `INSERT INTO observations(id,agent_id,project,title,content,obs_type,content_hash) VALUES('legacy-pg-ver','bot-a','proj','legacy title','legacy body','pattern','legacy-hash')`); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()

	db := pgOpenSchemaDB(t, schemaDSN, Options{})
	wantDB := pgCurrentDatabase(t, dsn)
	_ = wantDB
	var count, latest int
	if err := db.sql.QueryRowContext(ctx, `SELECT count(*),MAX(version) FROM pg_schema_migrations`).Scan(&count, &latest); err != nil || count != 2 || latest != 2 {
		t.Fatalf("PG upgraded ledger count=%d latest=%d err=%v", count, latest, err)
	}
	var content string
	if err := db.sql.QueryRowContext(ctx, `SELECT content FROM observations WHERE id='legacy-pg-ver'`).Scan(&content); err != nil || content != "legacy body" {
		t.Fatalf("legacy PG observation changed: %q err=%v", content, err)
	}
	for _, col := range []string{"id", "observation_id", "project", "author_id", "reviewer_id", "content_hash", "decision", "reason", "evidence_ref", "event_key", "payload_hash", "created_at", "revision"} {
		var exists bool
		if err := db.sql.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM information_schema.columns WHERE table_schema=$1 AND table_name='observation_verifications' AND column_name=$2)`, schema, col).Scan(&exists); err != nil || !exists {
			t.Fatalf("missing PG column %s err=%v", col, err)
		}
	}
	// Exactly two unique B-tree indexes beyond the primary key; no GIN/trgm.
	rows, err := db.sql.QueryContext(ctx, `SELECT indexname, indexdef FROM pg_indexes WHERE schemaname=$1 AND tablename='observation_verifications' ORDER BY indexname`, schema)
	if err != nil {
		t.Fatal(err)
	}
	var explicit []string
	for rows.Next() {
		var name, def string
		if err := rows.Scan(&name, &def); err != nil {
			t.Fatal(err)
		}
		if name == "observation_verifications_pkey" {
			continue
		}
		if !strings.Contains(def, "CREATE UNIQUE INDEX") || !strings.Contains(def, "USING btree") || strings.Contains(def, "WHERE") || strings.Contains(def, "gin") {
			t.Fatalf("unexpected PG verification index: %s", def)
		}
		explicit = append(explicit, name)
	}
	_ = rows.Close()
	if len(explicit) != 2 || explicit[0] != "idx_observation_verifications_event_key" || explicit[1] != "idx_observation_verifications_revision" {
		t.Fatalf("PG verification explicit indexes=%v want 2 unique btree", explicit)
	}
	var nonPrimaryUnique int
	if err := db.sql.QueryRowContext(ctx, `SELECT count(*) FROM pg_index i JOIN pg_class c ON c.oid=i.indrelid JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relname='observation_verifications' AND NOT i.indisprimary AND i.indisunique`, schema).Scan(&nonPrimaryUnique); err != nil || nonPrimaryUnique != 2 {
		t.Fatalf("PG non-primary unique indexes=%d err=%v", nonPrimaryUnique, err)
	}
	_ = db.Close()
	for i := 0; i < 2; i++ {
		again := pgOpenSchemaDB(t, schemaDSN, Options{})
		if err := again.sql.QueryRowContext(ctx, `SELECT count(*),MAX(version) FROM pg_schema_migrations`).Scan(&count, &latest); err != nil || count != 2 || latest != 2 {
			t.Fatalf("PG repeat open count=%d latest=%d err=%v", count, latest, err)
		}
		_ = again.Close()
	}
	_ = admin
}
