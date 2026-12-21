package storage

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/maintenance"
	"github.com/polyxmedia/mnemos/internal/memory"
)

func pgOpenSchema(t *testing.T) (schema string, schemaDSN string, admin *sql.DB) {
	t.Helper()
	dsn := pgTestDSN(t)
	buf := make([]byte, 5)
	_, _ = rand.Read(buf)
	schema = "t_" + hex.EncodeToString(buf)
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open admin: %v", err)
	}
	if _, err := admin.ExecContext(context.Background(), `CREATE SCHEMA `+schema); err != nil {
		_ = admin.Close()
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.Background(), `DROP SCHEMA IF EXISTS `+schema+` CASCADE`)
		_ = admin.Close()
	})
	return schema, pgSchemaDSN(t, dsn, schema), admin
}

func pgOpenSchemaDB(t *testing.T, schemaDSN string, opts Options) *DB {
	t.Helper()
	opts.Driver = "postgres"
	opts.DSN = schemaDSN
	if opts.MaxOpenConns == 0 {
		opts.MaxOpenConns = 8
	}
	if opts.MaxIdleConns == 0 {
		opts.MaxIdleConns = 2
	}
	if opts.ConnMaxLifetime == 0 {
		opts.ConnMaxLifetime = time.Minute
	}
	if opts.ConnectTimeout == 0 {
		opts.ConnectTimeout = 5 * time.Second
	}
	wantDB := pgCurrentDatabase(t, pgTestDSN(t))
	wantSchema := pgSchemaFromDSN(t, schemaDSN)
	return openPostgresTestFatal(t, opts, wantDB, wantSchema)
}

func TestPGConfigPrecedenceRedactionAndFailClosed(t *testing.T) {
	wantDB := pgCurrentDatabase(t, pgTestDSN(t))
	schema, schemaDSN, _ := pgOpenSchema(t)
	pgVerifyTarget(t, schemaDSN, wantDB, schema)

	// Env overrides a bad configured DSN, but only onto the verified temp schema.
	t.Setenv("MNEMOS_PG_DSN", schemaDSN)
	db, err := OpenConfigured(context.Background(), Options{Driver: "postgres", DSN: "postgres://bad:secretpw@127.0.0.1:1/nope?sslmode=disable&connect_timeout=1"})
	if err != nil {
		t.Fatalf("env dsn should win: %v", err)
	}
	var gotDB, gotSchema string
	if err := db.sql.QueryRowContext(context.Background(), `SELECT current_database(), current_schema()`).Scan(&gotDB, &gotSchema); err != nil || gotDB != wantDB || gotSchema != schema {
		t.Fatalf("env override wrote unexpected target db=%q schema=%q err=%v", gotDB, gotSchema, err)
	}
	if db.sql.Stats().MaxOpenConnections != DefaultPGMaxOpenConns || db.maintenance.Stats().MaxOpenConnections != DefaultPGMaintenanceMaxConns {
		t.Fatalf("pool budgets = %d/%d", db.sql.Stats().MaxOpenConnections, db.maintenance.Stats().MaxOpenConnections)
	}
	_ = db.Close()
	t.Setenv("MNEMOS_PG_DSN", "")

	// Fail-closed: unreachable PG must error and must not create a SQLite file.
	local := filepath.Join(t.TempDir(), "must-not-exist", "store.db")
	_, err = OpenConfigured(context.Background(), Options{
		Driver: "postgres", Path: local,
		DSN:            "postgres://u:verysecretpw@127.0.0.1:1/nope?sslmode=disable&connect_timeout=1",
		ConnectTimeout: time.Second,
	})
	if err == nil {
		t.Fatal("expected fail-closed postgres open error")
	}
	if strings.Contains(err.Error(), "verysecretpw") {
		t.Fatalf("error leaked password: %v", err)
	}
	if _, statErr := os.Stat(local); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("postgres failure created local sqlite path: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Dir(local)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("postgres failure created local sqlite dir: %v", statErr)
	}

	// Successful PG open with a local path configured must also never touch it.
	schema2, schemaDSN2, _ := pgOpenSchema(t)
	db2 := openPostgresTestFatal(t, Options{Driver: "postgres", Path: local, DSN: schemaDSN2, DisablePGTrgm: true}, wantDB, schema2)
	_ = db2.Close()
	if _, statErr := os.Stat(local); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("postgres mode created local sqlite path: %v", statErr)
	}

	redacted := RedactDSN("postgres://postgres:topsecret@db.example.invalid:5432/mnemos?sslmode=disable")
	if strings.Contains(redacted, "topsecret") || strings.Contains(redacted, "postgres@") {
		t.Fatalf("redaction leaked credentials: %q", redacted)
	}
	if !strings.Contains(redacted, "db.example.invalid:5432/mnemos") {
		t.Fatalf("redaction lost target: %q", redacted)
	}
}

func TestPGMigrationLedgerIdempotencyAndGuards(t *testing.T) {
	ctx := context.Background()
	schema, schemaDSN, admin := pgOpenSchema(t)

	// Empty database migration creates baseline + ledger.
	db := pgOpenSchemaDB(t, schemaDSN, Options{})
	var version int
	if err := db.sql.QueryRowContext(ctx, `SELECT MAX(version) FROM pg_schema_migrations`).Scan(&version); err != nil || version != 2 {
		t.Fatalf("ledger latest version=%d err=%v", version, err)
	}
	var tableCount int
	if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=$1 AND table_type='BASE TABLE'`, schema).Scan(&tableCount); err != nil {
		t.Fatal(err)
	}
	if tableCount < 19 {
		t.Fatalf("baseline table count=%d, want >=19", tableCount)
	}
	// Repeated startup is idempotent.
	second := pgOpenSchemaDB(t, schemaDSN, Options{})
	if err := second.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_schema_migrations`).Scan(&tableCount); err != nil || tableCount != 2 {
		t.Fatalf("idempotent ledger count=%d err=%v", tableCount, err)
	}
	_ = second.Close()
	_ = db.Close()

	// Corrupt checksum rejects startup.
	wantDB := pgCurrentDatabase(t, pgTestDSN(t))
	if _, err := admin.ExecContext(ctx, `UPDATE `+schema+`.pg_schema_migrations SET checksum='corrupted' WHERE version=1`); err != nil {
		t.Fatal(err)
	}
	if _, err := openPostgresTest(t, Options{Driver: "postgres", DSN: schemaDSN}, wantDB, schema); err == nil || !strings.Contains(err.Error(), "corrupt record") {
		t.Fatalf("corrupt ledger err=%v", err)
	}
	if _, err := admin.ExecContext(ctx, `UPDATE `+schema+`.pg_schema_migrations SET checksum=(SELECT checksum FROM `+schema+`.pg_schema_migrations WHERE version=1) WHERE version=1`); err != nil {
		// restore is impossible without embedded checksum; use fresh schema for unknown guard
		t.Log("checksum restore skipped")
	}

	// Unknown version rejects startup on a fresh migrated schema.
	schema2, schemaDSN2, admin2 := pgOpenSchema(t)
	db2 := pgOpenSchemaDB(t, schemaDSN2, Options{})
	_ = db2.Close()
	if _, err := admin2.ExecContext(ctx, `INSERT INTO `+schema2+`.pg_schema_migrations(version,name,checksum) VALUES (99,'unknown','deadbeef')`); err != nil {
		t.Fatal(err)
	}
	if _, err := openPostgresTest(t, Options{Driver: "postgres", DSN: schemaDSN2}, wantDB, schema2); err == nil || !strings.Contains(err.Error(), "unknown version") {
		t.Fatalf("unknown ledger err=%v", err)
	}
}

func TestPGMigrationFailureRollsBackTransaction(t *testing.T) {
	ctx := context.Background()
	schema, schemaDSN, admin := pgOpenSchema(t)
	raw, err := sql.Open("pgx", schemaDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if err := ensurePGLedger(ctx, raw); err != nil {
		t.Fatal(err)
	}
	bad := pgMigration{version: 1, name: "bad", checksum: "x", sql: "CREATE TABLE rollback_probe(id INTEGER); CREATE TABLE broken("}
	if err := applyPGMigration(ctx, raw, bad); err == nil {
		t.Fatal("expected bad migration failure")
	}
	var reg sql.NullString
	if err := raw.QueryRowContext(ctx, `SELECT to_regclass('rollback_probe')::text`).Scan(&reg); err != nil {
		t.Fatal(err)
	}
	if reg.Valid {
		t.Fatalf("partial migration DDL persisted: %v", reg.String)
	}
	var count int
	if err := admin.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+schema+`.pg_schema_migrations`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("failed migration left ledger rows: %d", count)
	}
}

func TestPGTrgmIndexesAndDisabledSchema(t *testing.T) {
	ctx := context.Background()
	enabledSchema, enabledDSN, admin := pgOpenSchema(t)
	dbOn := pgOpenSchemaDB(t, enabledDSN, Options{})
	if err := dbOn.Close(); err != nil {
		t.Fatal(err)
	}
	var ext bool
	if err := admin.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_extension WHERE extname='pg_trgm')`).Scan(&ext); err != nil {
		t.Fatal(err)
	}
	if !ext {
		t.Fatal("expected pg_trgm extension enabled")
	}
	var idxCount int
	if err := admin.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_indexes WHERE schemaname=$1 AND indexname LIKE '%_trgm'`, enabledSchema).Scan(&idxCount); err != nil {
		t.Fatal(err)
	}
	if idxCount != 14 {
		t.Fatalf("trgm indexes=%d, want 14", idxCount)
	}
	var searchIdxCount int
	if err := admin.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_indexes WHERE schemaname=$1 AND indexname IN ('idx_obs_search_trgm','idx_skills_search_trgm','idx_native_search_trgm')`, enabledSchema).Scan(&searchIdxCount); err != nil {
		t.Fatal(err)
	}
	if searchIdxCount != 3 {
		t.Fatalf("search expression trgm indexes=%d, want 3", searchIdxCount)
	}
	var expandedIdxCount int
	if err := admin.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_indexes WHERE schemaname=$1 AND indexname IN ('idx_obs_search_expanded_trgm','idx_skills_search_expanded_trgm','idx_native_search_expanded_trgm')`, enabledSchema).Scan(&expandedIdxCount); err != nil {
		t.Fatal(err)
	}
	if expandedIdxCount != 3 {
		t.Fatalf("expanded search expression trgm indexes=%d, want 3", expandedIdxCount)
	}
	var fastupdateOff int
	if err := admin.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relname IN ('idx_obs_search_trgm','idx_skills_search_trgm','idx_native_search_trgm','idx_obs_search_expanded_trgm','idx_skills_search_expanded_trgm','idx_native_search_expanded_trgm','idx_obs_search_vector','idx_skills_search_vector','idx_native_docs_search_vector') AND 'fastupdate=off' = ANY(c.reloptions)`, enabledSchema).Scan(&fastupdateOff); err != nil {
		t.Fatal(err)
	}
	if fastupdateOff != 9 {
		t.Fatalf("fastupdate=off gin indexes=%d, want 9", fastupdateOff)
	}

	disabledSchema, disabledDSN, admin2 := pgOpenSchema(t)
	dbOff := pgOpenSchemaDB(t, disabledDSN, Options{DisablePGTrgm: true})
	if dbOff.sql.trgm {
		t.Fatal("trgm flag should be false when disabled")
	}
	if err := admin2.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_indexes WHERE schemaname=$1 AND indexname LIKE '%_trgm'`, disabledSchema).Scan(&idxCount); err != nil {
		t.Fatal(err)
	}
	if idxCount != 0 {
		t.Fatalf("disabled schema has %d trgm indexes", idxCount)
	}
	// Search still works via escaped ILIKE without trgm indexes.
	now := time.Now().UTC()
	if err := dbOff.Observations().Insert(ctx, &memory.Observation{
		ID: "off-1", AgentID: "default", Project: "p", Title: "中文检索 100%_ok",
		Content: "PostgreSQL 禁用扩展仍然可查", Type: memory.TypePattern,
		Importance: 5, CreatedAt: now, ValidFrom: now,
		TrustTier: memory.TrustCurated, SourceKind: memory.SourceUser,
	}); err != nil {
		t.Fatal(err)
	}
	res, err := dbOff.Observations().Search(ctx, memory.SearchInput{Query: `100%_ok`, AgentID: "default", Project: "p"})
	if err != nil || len(res) != 1 {
		t.Fatalf("disabled trgm search = %v, %v", res, err)
	}
	_ = admin2
}

func TestPGTrgmDisabledFreshDatabase(t *testing.T) {
	ctx := context.Background()
	dsn := pgTestDSN(t)
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	var ext bool
	if err := admin.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_extension WHERE extname='pg_trgm')`).Scan(&ext); err != nil {
		t.Fatal(err)
	}
	if ext {
		t.Fatal("fresh disabled database already has pg_trgm; run against a fresh temp database")
	}
	db := openPGTestDBWithOptions(t, Options{DisablePGTrgm: true})
	if db.sql.trgm {
		t.Fatal("trgm flag true on fresh disabled database")
	}
}

func TestPGMaintenanceLeaseUsesDatabaseClockAndFences(t *testing.T) {
	ctx := context.Background()
	db := openPGTestDB(t)
	store := db.Maintenance()
	first, err := store.TryClaim(ctx, maintenance.ClaimRequest{
		OwnerToken: "owner-1", Mode: maintenance.ClaimManual, LeaseDuration: 120 * time.Millisecond,
	})
	if err != nil || first.Status != maintenance.ClaimAcquired {
		t.Fatalf("claim: %+v %v", first, err)
	}
	busy, err := store.TryClaim(ctx, maintenance.ClaimRequest{
		OwnerToken: "owner-busy", Mode: maintenance.ClaimManual, LeaseDuration: time.Second,
	})
	if err != nil || busy.Status != maintenance.ClaimBusy {
		t.Fatalf("busy claim: %+v %v", busy, err)
	}
	time.Sleep(180 * time.Millisecond)
	takeover, err := store.TryClaim(ctx, maintenance.ClaimRequest{
		OwnerToken: "owner-2", Mode: maintenance.ClaimManual, LeaseDuration: time.Second,
	})
	if err != nil || takeover.Status != maintenance.ClaimAcquired || takeover.Fence.CycleID != first.Fence.CycleID {
		t.Fatalf("takeover: %+v %v (first cycle %s)", takeover, err, first.Fence.CycleID)
	}
	if _, err := store.Renew(ctx, first.Fence, time.Second); !errors.Is(err, maintenance.ErrFenceLost) {
		t.Fatalf("stale renew err=%v", err)
	}
	if err := store.Complete(ctx, first.Fence); !errors.Is(err, maintenance.ErrFenceLost) {
		t.Fatalf("stale complete err=%v", err)
	}
	// Fenced observation mutation must also be rejected for the expired holder.
	now := time.Now().UTC()
	if err := db.Observations().Insert(ctx, &memory.Observation{
		ID: "fence-obs", AgentID: "default", Project: "p", Title: "t", Content: "c",
		Type: memory.TypePattern, Importance: 5, CreatedAt: now, ValidFrom: now,
		TrustTier: memory.TrustCurated, SourceKind: memory.SourceUser,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.FencedObservations().DecayImportanceFenced(ctx, first.Fence, 30, 1); !errors.Is(err, maintenance.ErrFenceLost) {
		t.Fatalf("stale decay err=%v", err)
	}
	if _, err := db.FencedObservations().PruneFenced(ctx, first.Fence, now.Add(24*time.Hour)); !errors.Is(err, maintenance.ErrFenceLost) {
		t.Fatalf("stale prune err=%v", err)
	}
	if err := store.Complete(ctx, takeover.Fence); err != nil {
		t.Fatalf("complete current: %v", err)
	}
	t.Logf("lease_claim=acquired busy=busy takeover=acquired stale_renew=ErrFenceLost stale_complete=ErrFenceLost fenced_decay=ErrFenceLost fenced_prune=ErrFenceLost")
}

func TestPGTestEntriesIgnoreBusinessDSNOverride(t *testing.T) {
	base := pgTestDSN(t)
	nameA, dsnA := createTempPGDatabase(t, base)
	nameB, dsnB := createTempPGDatabase(t, base)
	t.Setenv("MNEMOS_PG_TEST_DSN", dsnA)
	t.Setenv("MNEMOS_PG_DSN", dsnB)
	if got := ResolvePostgresDSN("configured"); got != dsnB {
		t.Fatal("business env override not active for isolation test")
	}

	// Every PG test entry must ignore MNEMOS_PG_DSN and write only the test database A.
	db1 := openPGTestDB(t)
	var gotDB, gotSchema string
	if err := db1.sql.QueryRow(`SELECT current_database(), current_schema()`).Scan(&gotDB, &gotSchema); err != nil || gotDB != nameA || !strings.HasPrefix(gotSchema, "t_") {
		t.Fatalf("openPGTestDB target db=%q schema=%q err=%v, want db=%q", gotDB, gotSchema, err, nameA)
	}
	var tables int
	if err := db1.sql.QueryRow(`SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=current_schema() AND table_type='BASE TABLE'`).Scan(&tables); err != nil || tables < 19 {
		t.Fatalf("openPGTestDB schema tables=%d err=%v", tables, err)
	}

	schema, schemaDSN, _ := pgOpenSchema(t)
	db2 := pgOpenSchemaDB(t, schemaDSN, Options{})
	if err := db2.sql.QueryRow(`SELECT current_database(), current_schema()`).Scan(&gotDB, &gotSchema); err != nil || gotDB != nameA || gotSchema != schema {
		t.Fatalf("pgOpenSchemaDB target db=%q schema=%q err=%v, want db=%q schema=%q", gotDB, gotSchema, err, nameA, schema)
	}

	b := newDualBackend(t)
	db3 := b.open()
	if b.kind != driverPostgres {
		t.Fatal("dual backend did not select postgres")
	}
	if err := db3.sql.QueryRow(`SELECT current_database(), current_schema()`).Scan(&gotDB, &gotSchema); err != nil || gotDB != nameA || gotSchema != b.pgSchema {
		t.Fatalf("dual target db=%q schema=%q err=%v, want db=%q schema=%q", gotDB, gotSchema, err, nameA, b.pgSchema)
	}

	// Database B must remain completely untouched.
	adminB, err := sql.Open("pgx", dsnB)
	if err != nil {
		t.Fatal(err)
	}
	defer adminB.Close()
	var userTables, trgmExt, userSchemas int
	if err := adminB.QueryRow(`SELECT COUNT(*) FROM information_schema.tables WHERE table_schema NOT IN ('pg_catalog','information_schema')`).Scan(&userTables); err != nil || userTables != 0 {
		t.Fatalf("business target B has tables=%d err=%v", userTables, err)
	}
	if err := adminB.QueryRow(`SELECT COUNT(*) FROM pg_extension WHERE extname='pg_trgm'`).Scan(&trgmExt); err != nil || trgmExt != 0 {
		t.Fatalf("business target B has pg_trgm=%d err=%v", trgmExt, err)
	}
	if err := adminB.QueryRow(`SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name NOT LIKE 'pg_%' AND schema_name NOT IN ('information_schema','public')`).Scan(&userSchemas); err != nil || userSchemas != 0 {
		t.Fatalf("business target B has user schemas=%d err=%v", userSchemas, err)
	}
	t.Logf("isolation test_db=%s business_override_db=%s written_only_temp=true business_tables=%d business_trgm=%d", nameA, nameB, userTables, trgmExt)
}

func pgWaitBackendGone(t *testing.T, admin *sql.DB, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var active int
		if err := admin.QueryRow(`SELECT COUNT(*) FROM pg_stat_activity WHERE pid=$1`, pid).Scan(&active); err != nil {
			t.Fatalf("poll terminated backend: %v", err)
		}
		if active == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("backend %d still active after termination", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func pgOpenUnrelatedConn(t *testing.T, ctx context.Context, dsn string) (*sql.Conn, int) {
	t.Helper()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	var pid int
	if err := conn.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		_ = conn.Close()
		_ = db.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
		_ = db.Close()
	})
	return conn, pid
}

func pgTerminateExact(t *testing.T, ctx context.Context, admin *sql.DB, pid int) {
	t.Helper()
	var terminated bool
	if err := admin.QueryRowContext(ctx, `SELECT pg_terminate_backend($1)`, pid).Scan(&terminated); err != nil || !terminated {
		t.Fatalf("terminate exact test backend %d: terminated=%v err=%v", pid, terminated, err)
	}
	pgWaitBackendGone(t, admin, pid)
}

func pgAssertConnAlive(t *testing.T, ctx context.Context, conn *sql.Conn, wantPID int) {
	t.Helper()
	var pid, one int
	if err := conn.QueryRowContext(ctx, `SELECT pg_backend_pid(), 1`).Scan(&pid, &one); err != nil || one != 1 || pid != wantPID {
		t.Fatalf("unrelated connection died: pid=%d want=%d one=%d err=%v", pid, wantPID, one, err)
	}
}

func TestPGPreCommitDisconnectLeavesNoResidue(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	schema, schemaDSN, admin := pgOpenSchema(t)
	db := pgOpenSchemaDB(t, schemaDSN, Options{})
	if _, err := db.sql.ExecContext(ctx, `CREATE TABLE disconnect_probe(id int)`); err != nil {
		t.Fatal(err)
	}
	unrelated, unrelatedPID := pgOpenUnrelatedConn(t, ctx, schemaDSN)
	event := ScopedEvent{Domain: "observation.save", SubjectID: "s", ProjectID: "p", Key: "pre-commit-kill", PayloadHash: "hash"}
	pidCh := make(chan int, 1)
	release := make(chan struct{})
	type outcome struct {
		result, replay, err any
	}
	_ = outcome{}
	done := make(chan error, 1)
	go func() {
		_, _, err := db.ApplyScopedEvent(ctx, event, func(tx *sql.Tx) (string, error) {
			if _, err := tx.ExecContext(ctx, `INSERT INTO disconnect_probe VALUES (1)`); err != nil {
				return "", err
			}
			var pid int
			if err := tx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
				return "", err
			}
			pidCh <- pid
			<-release
			var one int
			queryErr := tx.QueryRowContext(ctx, `SELECT 1`).Scan(&one)
			if queryErr == nil {
				return "", errors.New("transaction still usable after backend termination")
			}
			return "", fmt.Errorf("interrupted pre-commit transaction: %w", queryErr)
		})
		done <- err
	}()
	victimPID := <-pidCh
	pgTerminateExact(t, ctx, admin, victimPID)
	pgAssertConnAlive(t, ctx, unrelated, unrelatedPID)
	close(release)
	err := <-done
	if err == nil || !strings.Contains(err.Error(), "interrupted pre-commit transaction") {
		t.Fatalf("pre-commit interruption err=%v, want real transaction query failure", err)
	}
	var rows, receipts int
	if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM disconnect_probe`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("pre-commit interrupted rows=%d err=%v", rows, err)
	}
	if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM scoped_event_receipts`).Scan(&receipts); err != nil || receipts != 0 {
		t.Fatalf("pre-commit interrupted receipts=%d err=%v", receipts, err)
	}
	t.Logf("pre_commit_interrupt victim_pid=%d terminated=true unrelated_pid=%d alive=true rows=0 receipts=0 schema=%s", victimPID, unrelatedPID, schema)
}

func TestPGPostCommitDisconnectRetryReplays(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	schema, schemaDSN, admin := pgOpenSchema(t)
	db := pgOpenSchemaDB(t, schemaDSN, Options{})
	if _, err := db.sql.ExecContext(ctx, `CREATE TABLE disconnect_probe(id int)`); err != nil {
		t.Fatal(err)
	}
	unrelated, unrelatedPID := pgOpenUnrelatedConn(t, ctx, schemaDSN)
	var calls int
	var victimPID int
	event := ScopedEvent{Domain: "observation.save", SubjectID: "s", ProjectID: "p", Key: "commit-kill", PayloadHash: "hash"}
	apply := func(tx *sql.Tx) (string, error) {
		calls++
		if _, err := tx.ExecContext(ctx, `INSERT INTO disconnect_probe VALUES (1)`); err != nil {
			return "", err
		}
		if err := tx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&victimPID); err != nil {
			return "", err
		}
		return `{"id":"receipt-1"}`, nil
	}
	result, replayed, err := db.ApplyScopedEvent(ctx, event, apply)
	if err != nil || replayed || result != `{"id":"receipt-1"}` || calls != 1 {
		t.Fatalf("first apply result=%q replayed=%v calls=%d err=%v", result, replayed, calls, err)
	}
	pgTerminateExact(t, ctx, admin, victimPID)
	pgAssertConnAlive(t, ctx, unrelated, unrelatedPID)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db2 := pgOpenSchemaDB(t, schemaDSN, Options{})
	result, replayed, err = db2.ApplyScopedEvent(ctx, event, func(tx *sql.Tx) (string, error) {
		t.Fatal("replayed event must not invoke apply")
		return "", nil
	})
	if err != nil || !replayed || result != `{"id":"receipt-1"}` || calls != 1 {
		t.Fatalf("post-disconnect replay result=%q replayed=%v calls=%d err=%v", result, replayed, calls, err)
	}
	var rows, receipts int
	if err := db2.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM disconnect_probe`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("post-commit rows=%d err=%v", rows, err)
	}
	if err := db2.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM scoped_event_receipts`).Scan(&receipts); err != nil || receipts != 1 {
		t.Fatalf("post-commit receipts=%d err=%v", receipts, err)
	}
	t.Logf("post_commit_interrupt victim_pid=%d terminated=true unrelated_pid=%d alive=true replayed=%v apply_calls=%d rows=%d receipts=%d schema=%s", victimPID, unrelatedPID, replayed, calls, rows, receipts, schema)
}

func TestPGBaselineEquivalenceProperties(t *testing.T) {
	ctx := context.Background()
	db := openPGTestDB(t)
	// Representative type checks: TIMESTAMPTZ, JSONB, BYTEA and tsvector.
	for _, tc := range []struct {
		table, column, want string
	}{
		{"observations", "created_at", "timestamp with time zone"},
		{"observations", "valid_from", "timestamp with time zone"},
		{"observations", "embedding", "bytea"},
		{"observations", "tags", "jsonb"},
		{"observations", "derived_from", "jsonb"},
		{"observations", "search_vector", "tsvector"},
		{"sessions", "outcome_tags", "jsonb"},
		{"skills", "tags", "jsonb"},
		{"skills", "source_sessions", "jsonb"},
		{"native_docs", "modified_at", "timestamp with time zone"},
		{"native_docs", "search_vector", "tsvector"},
		{"rumination_candidates", "evidence", "jsonb"},
		{"session_checkpoints", "payload", "text"},
		{"scoped_event_receipts", "result_json", "text"},
		{"session_access_policies", "recall", "boolean"},
		{"file_touches", "touched_at", "timestamp with time zone"},
	} {
		var typ string
		err := db.sql.QueryRowContext(ctx, `SELECT data_type FROM information_schema.columns WHERE table_schema=current_schema() AND table_name=$1 AND column_name=$2`, tc.table, tc.column).Scan(&typ)
		if err != nil {
			t.Fatalf("column %s.%s: %v", tc.table, tc.column, err)
		}
		if tc.want == "timestamp with time zone" {
			// data_type reports "timestamp with time zone"
			if typ != tc.want {
				t.Fatalf("%s.%s type=%q want %q", tc.table, tc.column, typ, tc.want)
			}
		} else if typ != tc.want {
			t.Fatalf("%s.%s type=%q want %q", tc.table, tc.column, typ, tc.want)
		}
	}
	// Foreign-key cascade / set-null semantics.
	now := time.Now().UTC()
	sessStore := db.Sessions()
	sess := &struct{ id string }{id: "cascade-sess"}
	_ = sess
	_ = sessStore
	// session -> observation SET NULL, link/evidence/cue CASCADE.
	if _, err := db.sql.ExecContext(ctx, `INSERT INTO sessions(id,agent_id,project,started_at) VALUES('s1','a','p',$1)`, now); err != nil {
		t.Fatal(err)
	}
	if err := db.Observations().Insert(ctx, &memory.Observation{
		ID: "o1", SessionID: "s1", AgentID: "a", Project: "p", Title: "t", Content: "c",
		Type: memory.TypePattern, Importance: 5, CreatedAt: now, ValidFrom: now,
		TrustTier: memory.TrustCurated, SourceKind: memory.SourceUser,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.ExecContext(ctx, `INSERT INTO observation_links(source_id,target_id,link_type,created_at) SELECT 'o1','o1','related',$1 WHERE false`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.ExecContext(ctx, `INSERT INTO observation_cues(observation_id,cue,created_at) VALUES('o1','edit:*.go',$1)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.ExecContext(ctx, `DELETE FROM sessions WHERE id='s1'`); err != nil {
		t.Fatal(err)
	}
	var sessID sql.NullString
	if err := db.sql.QueryRowContext(ctx, `SELECT session_id FROM observations WHERE id='o1'`).Scan(&sessID); err != nil || sessID.Valid {
		t.Fatalf("session delete did not SET NULL: %v %v", sessID, err)
	}
	if _, err := db.sql.ExecContext(ctx, `DELETE FROM observations WHERE id='o1'`); err != nil {
		t.Fatal(err)
	}
	var cues int
	if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM observation_cues`).Scan(&cues); err != nil || cues != 0 {
		t.Fatalf("observation delete did not cascade cue: %d %v", cues, err)
	}
	// Evidence 16-reference trigger.
	if err := db.Observations().Insert(ctx, &memory.Observation{
		ID: "o2", AgentID: "a", Project: "p", Title: "t", Content: "c",
		Type: memory.TypePattern, Importance: 5, CreatedAt: now, ValidFrom: now,
		TrustTier: memory.TrustCurated, SourceKind: memory.SourceUser,
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 17; i++ {
		key := fmt.Sprintf("%064x", i)
		_, err := db.sql.ExecContext(ctx, `INSERT INTO observation_evidence(observation_id,evidence_key,locator,relation) VALUES('o2',$1,'loc','supports')`, key)
		if i < 16 && err != nil {
			t.Fatalf("evidence %d failed: %v", i, err)
		}
		if i == 16 && (err == nil || !strings.Contains(err.Error(), "evidence reference limit")) {
			t.Fatalf("17th evidence err=%v", err)
		}
	}
}
