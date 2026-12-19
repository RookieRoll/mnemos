package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func testPGDatabaseDSN(baseDSN, name string) string {
	if u, err := url.Parse(baseDSN); err == nil && u.Scheme != "" {
		u.Path = "/" + name
		return u.String()
	}
	fields := strings.Fields(baseDSN)
	out := fields[:0]
	replaced := false
	for _, f := range fields {
		if key, _, ok := strings.Cut(f, "="); ok && strings.EqualFold(key, "dbname") {
			out = append(out, "dbname="+name)
			replaced = true
		} else {
			out = append(out, f)
		}
	}
	if !replaced {
		out = append(out, "dbname="+name)
	}
	return strings.Join(out, " ")
}

func createTestPGDatabase(t *testing.T, baseDSN string) (string, string) {
	t.Helper()
	buf := make([]byte, 8)
	_, _ = rand.Read(buf)
	name := "mnemos_pg_test_" + hex.EncodeToString(buf)
	admin, err := sql.Open("pgx", baseDSN)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(`CREATE DATABASE ` + name); err != nil {
		_ = admin.Close()
		t.Fatalf("create temp database: %v", err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(`DROP DATABASE IF EXISTS ` + name); err != nil {
			t.Errorf("drop temp database %s: %v", name, err)
		}
		_ = admin.Close()
	})
	return name, testPGDatabaseDSN(baseDSN, name)
}

type pgReviewSnapshot struct {
	tables, columns, indexes, trgmExt, trgmIndexes int
}

func snapshotPGReviewDB(t *testing.T, dsn string) pgReviewSnapshot {
	t.Helper()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var s pgReviewSnapshot
	if err := db.QueryRow(`SELECT COUNT(*) FROM information_schema.tables WHERE table_schema NOT IN ('pg_catalog','information_schema')`).Scan(&s.tables); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM information_schema.columns WHERE table_schema NOT IN ('pg_catalog','information_schema')`).Scan(&s.columns); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM pg_indexes WHERE schemaname NOT IN ('pg_catalog','information_schema')`).Scan(&s.indexes); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM pg_extension WHERE extname='pg_trgm'`).Scan(&s.trgmExt); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM pg_indexes WHERE indexname LIKE '%_trgm'`).Scan(&s.trgmIndexes); err != nil {
		t.Fatal(err)
	}
	return s
}

func verifyTestPGTarget(t *testing.T, dsn, wantDB, wantSchema string) {
	t.Helper()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var gotDB, gotSchema string
	if err := db.QueryRow(`SELECT current_database(), current_schema()`).Scan(&gotDB, &gotSchema); err != nil {
		t.Fatal(err)
	}
	if gotDB != wantDB || gotSchema != wantSchema {
		t.Fatalf("test target mismatch db=%q schema=%q want db=%q schema=%q", gotDB, gotSchema, wantDB, wantSchema)
	}
}

func TestPGMaintenanceEvidenceReviewEmptyAndInitializedReadOnly(t *testing.T) {
	base := strings.TrimSpace(os.Getenv("MNEMOS_PG_TEST_DSN"))
	if base == "" {
		t.Skip("MNEMOS_PG_TEST_DSN not set")
	}
	ctx := context.Background()

	// Empty database: review must fail closed and leave zero schema objects.
	emptyName, emptyDSN := createTestPGDatabase(t, base)
	verifyTestPGTarget(t, emptyDSN, emptyName, "public")
	t.Setenv("MNEMOS_PG_DSN", emptyDSN)
	_, emptyCtx := selectedConfig(t, "[storage]\ndriver = \"postgres\"\n")
	raw := captureStdout(t, func() {
		if err := runMaintenance(emptyCtx, []string{"review-evidence", "--project", "p"}); err == nil {
			t.Fatal("review of empty postgres database succeeded")
		}
	})
	if !strings.Contains(raw, `"storage_unavailable"`) {
		t.Fatalf("empty database review error=%s", raw)
	}
	if strings.Contains(raw, "password=") {
		t.Fatalf("review error leaked DSN password: %s", raw)
	}
	beforeEmpty := snapshotPGReviewDB(t, emptyDSN)
	if beforeEmpty.tables != 0 || beforeEmpty.columns != 0 || beforeEmpty.indexes != 0 || beforeEmpty.trgmExt != 0 || beforeEmpty.trgmIndexes != 0 {
		t.Fatalf("empty database was mutated by review: %+v", beforeEmpty)
	}

	// Initialized database without pg_trgm: review returns the seeded item and
	// leaves every schema object/count unchanged.
	initName, initDSN := createTestPGDatabase(t, base)
	verifyTestPGTarget(t, initDSN, initName, "public")
	t.Setenv("MNEMOS_PG_DSN", initDSN)
	db, err := storage.OpenConfigured(ctx, storage.Options{
		Driver: "postgres", DSN: initDSN, DisablePGTrgm: true, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("init temp postgres db: %v", err)
	}
	svc := memory.NewService(memory.Config{Store: db.Observations()})
	saved, err := svc.Save(ctx, memory.SaveInput{
		Project: "p", AgentID: "default", Title: "deployment guidance", Content: "deployment guidance",
		Type:     memory.TypeConvention,
		Evidence: []memory.EvidenceReference{{Locator: "https://example.invalid/deploy", Relation: "supports"}},
	})
	if err != nil {
		t.Fatalf("seed observation: %v", err)
	}
	if _, err := svc.CheckEvidence(ctx, memory.EvidenceCheckInput{
		ObservationID: saved.Observation.ID, EvidenceKey: saved.Observation.Evidence[0].Key, Status: "changed",
	}); err != nil {
		t.Fatalf("seed evidence check: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	before := snapshotPGReviewDB(t, initDSN)
	if before.trgmExt != 0 || before.trgmIndexes != 0 {
		t.Fatalf("fresh disabled database unexpectedly has pg_trgm: %+v", before)
	}
	_, initCtx := selectedConfig(t, "[storage]\ndriver = \"postgres\"\n")
	var out struct {
		Items     []storage.EvidenceReviewItem
		Truncated bool
	}
	raw = captureStdout(t, func() {
		if err := runMaintenance(initCtx, []string{"review-evidence", "--project", "p"}); err != nil {
			t.Fatalf("review initialized postgres: %v", err)
		}
	})
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("decode review response: %v", err)
	}
	if len(out.Items) != 1 || out.Items[0].Status != "changed" || out.Items[0].CheckedAt == nil {
		t.Fatalf("review items=%+v truncated=%v", out.Items, out.Truncated)
	}
	after := snapshotPGReviewDB(t, initDSN)
	if after != before {
		t.Fatalf("review mutated initialized database: before=%+v after=%+v", before, after)
	}
	ro, err := storage.OpenPostgresReadOnly(ctx, storage.Options{DSN: initDSN})
	if err != nil {
		t.Fatalf("open read-only: %v", err)
	}
	if _, err := ro.ExecContext(ctx, `UPDATE sessions SET goal='must-not-write'`); err == nil {
		t.Fatal("read-only PostgreSQL connection accepted a write")
	}
	_ = ro.Close()
	t.Logf("pg_review empty_db_schema=0 init_before=%+v init_after=%+v items=1 read_only_write=rejected", before, after)
}
