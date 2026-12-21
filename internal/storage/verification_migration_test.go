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
	if _, err := raw.Exec(`INSERT INTO observations(id,agent_id,project,title,content,obs_type,content_hash,source_kind,trust_tier) VALUES('legacy-ver','bot-a','proj','legacy title','legacy body','pattern','legacy-hash','user','curated')`); err != nil {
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
	if err := db.SQL().QueryRow(`SELECT count(*),max(version) FROM schema_migrations`).Scan(&count, &latest); err != nil || count != 20 || latest != 20 {
		t.Fatalf("ledger count=%d latest=%d err=%v", count, latest, err)
	}
	var content string
	if err := db.SQL().QueryRow(`SELECT content FROM observations WHERE id='legacy-ver'`).Scan(&content); err != nil || content != "legacy body" {
		t.Fatalf("legacy observation changed: %q err=%v", content, err)
	}
	required := []string{"id", "observation_id", "project", "author_id", "reviewer_id", "content_hash", "decision", "reason", "evidence_ref", "event_key", "payload_hash", "trusted", "created_at", "revision"}
	for _, col := range required {
		var exists bool
		if err := db.SQL().QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('observation_verifications') WHERE name=?)`, col).Scan(&exists); err != nil || !exists {
			t.Fatalf("missing column %s err=%v", col, err)
		}
	}
	// id is NOT NULL without PRIMARY KEY, so SQLite adds no implicit autoindex.
	var idNotNull, idPK int
	if err := db.SQL().QueryRow(`SELECT "notnull", pk FROM pragma_table_info('observation_verifications') WHERE name='id'`).Scan(&idNotNull, &idPK); err != nil || idNotNull != 1 || idPK != 0 {
		t.Fatalf("id column notnull=%d pk=%d err=%v want NOT NULL non-PK", idNotNull, idPK, err)
	}
	var autoIndexes int
	if err := db.SQL().QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='index' AND name LIKE 'sqlite_autoindex_%' AND tbl_name='observation_verifications'`).Scan(&autoIndexes); err != nil || autoIndexes != 0 {
		t.Fatalf("implicit autoindexes=%d err=%v want 0", autoIndexes, err)
	}
	rows, err := db.SQL().Query(`SELECT name, COALESCE(sql,'') FROM sqlite_master WHERE type='index' AND tbl_name='observation_verifications' ORDER BY name`)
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
			t.Fatalf("verification index not unique: %s %q", name, def)
		}
		indexes = append(indexes, name)
	}
	_ = rows.Close()
	if len(indexes) != 2 || indexes[0] != "idx_observation_verifications_event_key" || indexes[1] != "idx_observation_verifications_revision" {
		t.Fatalf("actual catalog verification indexes=%v want exactly 2", indexes)
	}
	var pragmaIndexCount int
	if err := db.SQL().QueryRow(`SELECT count(*) FROM pragma_index_list('observation_verifications')`).Scan(&pragmaIndexCount); err != nil || pragmaIndexCount != 2 {
		t.Fatalf("pragma index_list count=%d err=%v want 2", pragmaIndexCount, err)
	}
	var legacyIndexes, legacyGrant int
	if err := db.SQL().QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='index' AND tbl_name='observation_verification_legacy'`).Scan(&legacyIndexes); err != nil || legacyIndexes != 0 {
		t.Fatalf("legacy marker indexes=%d err=%v want 0", legacyIndexes, err)
	}
	if err := db.SQL().QueryRow(`SELECT count(*) FROM observation_verification_legacy WHERE observation_id='legacy-ver'`).Scan(&legacyGrant); err != nil || legacyGrant != 1 {
		t.Fatalf("legacy backfill grant=%d err=%v want 1", legacyGrant, err)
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
		if err := again.SQL().QueryRow(`SELECT count(*),max(version) FROM schema_migrations`).Scan(&count, &latest); err != nil || count != 20 || latest != 20 {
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
	if len(migrations) != 3 || migrations[0].version != 1 || migrations[1].version != 2 || migrations[1].name != "observation_verifications" || migrations[2].version != 3 || migrations[2].name != "memory_scopes" {
		t.Fatalf("PG migrations=%+v want baseline + 0002_observation_verifications + 0003_memory_scopes", migrations)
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
	if _, err := raw.ExecContext(ctx, `INSERT INTO observations(id,agent_id,project,title,content,obs_type,content_hash,source_kind,trust_tier) VALUES('legacy-pg-ver','bot-a','proj','legacy title','legacy body','pattern','legacy-hash','user','curated')`); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()

	db := pgOpenSchemaDB(t, schemaDSN, Options{})
	wantDB := pgCurrentDatabase(t, dsn)
	_ = wantDB
	var count, latest int
	if err := db.sql.QueryRowContext(ctx, `SELECT count(*),MAX(version) FROM pg_schema_migrations`).Scan(&count, &latest); err != nil || count != 3 || latest != 3 {
		t.Fatalf("PG upgraded ledger count=%d latest=%d err=%v", count, latest, err)
	}
	var content string
	if err := db.sql.QueryRowContext(ctx, `SELECT content FROM observations WHERE id='legacy-pg-ver'`).Scan(&content); err != nil || content != "legacy body" {
		t.Fatalf("legacy PG observation changed: %q err=%v", content, err)
	}
	for _, col := range []string{"id", "observation_id", "project", "author_id", "reviewer_id", "content_hash", "decision", "reason", "evidence_ref", "event_key", "payload_hash", "trusted", "created_at", "revision"} {
		var exists bool
		if err := db.sql.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM information_schema.columns WHERE table_schema=$1 AND table_name='observation_verifications' AND column_name=$2)`, schema, col).Scan(&exists); err != nil || !exists {
			t.Fatalf("missing PG column %s err=%v", col, err)
		}
	}
	// Actual PG catalog including implicit indexes: exactly two indexes total,
	// no primary-key constraint/index, both unique btree non-partial.
	var idNullable string
	if err := db.sql.QueryRowContext(ctx, `SELECT is_nullable FROM information_schema.columns WHERE table_schema=$1 AND table_name='observation_verifications' AND column_name='id'`, schema).Scan(&idNullable); err != nil || idNullable != "NO" {
		t.Fatalf("PG id nullable=%q err=%v want NO", idNullable, err)
	}
	var pgPKCount int
	if err := db.sql.QueryRowContext(ctx, `SELECT count(*) FROM pg_constraint c JOIN pg_class t ON t.oid=c.conrelid JOIN pg_namespace n ON n.oid=t.relnamespace WHERE n.nspname=$1 AND t.relname='observation_verifications' AND c.contype='p'`, schema).Scan(&pgPKCount); err != nil || pgPKCount != 0 {
		t.Fatalf("PG verification primary constraints=%d err=%v want 0", pgPKCount, err)
	}
	var catalogIndexCount int
	if err := db.sql.QueryRowContext(ctx, `SELECT count(*) FROM pg_index i JOIN pg_class c ON c.oid=i.indrelid JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relname='observation_verifications'`, schema).Scan(&catalogIndexCount); err != nil || catalogIndexCount != 2 {
		t.Fatalf("PG pg_index total indexes=%d err=%v want 2", catalogIndexCount, err)
	}
	rows, err := db.sql.QueryContext(ctx, `SELECT indexname, indexdef FROM pg_indexes WHERE schemaname=$1 AND tablename='observation_verifications' ORDER BY indexname`, schema)
	if err != nil {
		t.Fatal(err)
	}
	var indexes []string
	for rows.Next() {
		var name, def string
		if err := rows.Scan(&name, &def); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(def, "CREATE UNIQUE INDEX") || !strings.Contains(def, "USING btree") || strings.Contains(def, "WHERE") || strings.Contains(def, "gin") {
			t.Fatalf("unexpected PG verification index: %s %s", name, def)
		}
		indexes = append(indexes, name)
	}
	_ = rows.Close()
	if len(indexes) != 2 || indexes[0] != "idx_observation_verifications_event_key" || indexes[1] != "idx_observation_verifications_revision" {
		t.Fatalf("PG catalog verification indexes=%v want exactly 2", indexes)
	}
	var legacyIndexes, legacyGrant int
	if err := db.sql.QueryRowContext(ctx, `SELECT count(*) FROM pg_indexes WHERE schemaname=$1 AND tablename='observation_verification_legacy'`, schema).Scan(&legacyIndexes); err != nil || legacyIndexes != 0 {
		t.Fatalf("PG legacy marker indexes=%d err=%v want 0", legacyIndexes, err)
	}
	if err := db.sql.QueryRowContext(ctx, `SELECT count(*) FROM observation_verification_legacy WHERE observation_id='legacy-pg-ver'`).Scan(&legacyGrant); err != nil || legacyGrant != 1 {
		t.Fatalf("PG legacy backfill grant=%d err=%v want 1", legacyGrant, err)
	}
	_ = db.Close()
	for i := 0; i < 2; i++ {
		again := pgOpenSchemaDB(t, schemaDSN, Options{})
		if err := again.sql.QueryRowContext(ctx, `SELECT count(*),MAX(version) FROM pg_schema_migrations`).Scan(&count, &latest); err != nil || count != 3 || latest != 3 {
			t.Fatalf("PG repeat open count=%d latest=%d err=%v", count, latest, err)
		}
		_ = again.Close()
	}
	_ = admin
}
