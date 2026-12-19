package storage

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/memory"
)

func TestMain(m *testing.M) {
	// Business MNEMOS_PG_DSN must never steer storage tests; precedence is
	// exercised only through a test-scoped Setenv on a generated temp schema.
	_ = os.Unsetenv("MNEMOS_PG_DSN")
	os.Exit(m.Run())
}

func pgTestDSN(t *testing.T) string {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("MNEMOS_PG_TEST_DSN"))
	if dsn == "" {
		t.Skip("MNEMOS_PG_TEST_DSN not set")
	}
	return dsn
}

func pgCurrentDatabase(t *testing.T, dsn string) string {
	t.Helper()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open target probe: %v", err)
	}
	defer db.Close()
	var name string
	if err := db.QueryRow(`SELECT current_database()`).Scan(&name); err != nil {
		t.Fatalf("read target database: %v", err)
	}
	return name
}

func pgVerifyTarget(t *testing.T, dsn, wantDB, wantSchema string) {
	t.Helper()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open target verifier: %v", err)
	}
	defer db.Close()
	var name, schema string
	if err := db.QueryRow(`SELECT current_database(), current_schema()`).Scan(&name, &schema); err != nil {
		t.Fatalf("verify target: %v", err)
	}
	if name != wantDB || schema != wantSchema {
		t.Fatalf("test target mismatch: got db=%q schema=%q want db=%q schema=%q", name, schema, wantDB, wantSchema)
	}
}

func pgSchemaFromDSN(t *testing.T, dsn string) string {
	t.Helper()
	if u, err := url.Parse(dsn); err == nil && u.Scheme != "" {
		if schema := u.Query().Get("search_path"); schema != "" {
			return schema
		}
	}
	for _, f := range strings.Fields(dsn) {
		if key, val, ok := strings.Cut(f, "="); ok && strings.EqualFold(key, "search_path") {
			return val
		}
	}
	t.Fatalf("test dsn has no search_path schema")
	return ""
}

func openPostgresTest(t *testing.T, opts Options, wantDB, wantSchema string) (*DB, error) {
	t.Helper()
	pgVerifyTarget(t, opts.DSN, wantDB, wantSchema)
	db, err := openPostgresResolved(context.Background(), opts, opts.DSN)
	if err != nil {
		return nil, err
	}
	var gotDB, gotSchema string
	if err := db.sql.QueryRowContext(context.Background(), `SELECT current_database(), current_schema()`).Scan(&gotDB, &gotSchema); err != nil {
		_ = db.Close()
		t.Fatalf("verify opened target: %v", err)
	}
	if gotDB != wantDB || gotSchema != wantSchema {
		_ = db.Close()
		t.Fatalf("opened target mismatch: got db=%q schema=%q want db=%q schema=%q", gotDB, gotSchema, wantDB, wantSchema)
	}
	return db, nil
}

func openPostgresTestFatal(t *testing.T, opts Options, wantDB, wantSchema string) *DB {
	t.Helper()
	db, err := openPostgresTest(t, opts, wantDB, wantSchema)
	if err != nil {
		t.Fatalf("open postgres schema: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func pgDatabaseDSN(t *testing.T, baseDSN, name string) string {
	t.Helper()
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

func createTempPGDatabase(t *testing.T, baseDSN string) (string, string) {
	t.Helper()
	buf := make([]byte, 8)
	_, _ = rand.Read(buf)
	name := "mnemos_pg_test_" + hex.EncodeToString(buf)
	admin, err := sql.Open("pgx", baseDSN)
	if err != nil {
		t.Fatalf("open database admin: %v", err)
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
	return name, pgDatabaseDSN(t, baseDSN, name)
}

func pgSchemaDSN(t *testing.T, dsn, schema string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil || u.Scheme == "" {
		return dsn + " search_path=" + schema
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}

func openPGTestDB(t *testing.T) *DB {
	t.Helper()
	return openPGTestDBWithOptions(t, Options{MaxOpenConns: 8, MaxIdleConns: 2, ConnMaxLifetime: time.Minute, ConnectTimeout: 5 * time.Second})
}

func openPGTestDBWithOptions(t *testing.T, opts Options) *DB {
	t.Helper()
	dsn := pgTestDSN(t)
	wantDB := pgCurrentDatabase(t, dsn)
	buf := make([]byte, 5)
	_, _ = rand.Read(buf)
	schema := "t_" + hex.EncodeToString(buf)
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open pg admin: %v", err)
	}
	if _, err := admin.ExecContext(context.Background(), `CREATE SCHEMA `+schema); err != nil {
		_ = admin.Close()
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.Background(), `DROP SCHEMA IF EXISTS `+schema+` CASCADE`)
		_ = admin.Close()
	})
	opts.Driver = "postgres"
	opts.DSN = pgSchemaDSN(t, dsn, schema)
	return openPostgresTestFatal(t, opts, wantDB, schema)
}

func TestPostgresSmokeCRUDAndSearch(t *testing.T) {
	db := openPGTestDB(t)
	ctx := context.Background()
	store := db.Observations()
	now := time.Now().UTC()
	o := &memory.Observation{
		ID: "pg-smoke-1", AgentID: "default", Project: "mnemos",
		Title: "数据库检索优化", Content: "PostgreSQL 全文检索与中文短词 100%_literal\\escape 测试",
		Type: memory.TypePattern, Tags: []string{"go", "postgres"}, Importance: 7,
		CreatedAt: now, ValidFrom: now, DerivedFrom: []string{"parent-1"},
		TrustTier: memory.TrustCurated, SourceKind: memory.SourceUser,
		Embedding: []float32{0.25, -0.5, 0.75},
	}
	if err := store.Insert(ctx, o); err != nil {
		t.Fatalf("insert: %v", err)
	}
	got, err := store.Get(ctx, o.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Title != o.Title || len(got.Tags) != 2 || len(got.Embedding) != 3 || got.Embedding[2] != 0.75 {
		t.Fatalf("roundtrip mismatch: %+v", got)
	}
	for _, q := range []string{"检", "检索", "PostgreSQL 全文检索", `100%_literal\escape`} {
		results, err := store.Search(ctx, memory.SearchInput{Query: q, AgentID: "default", Project: "mnemos", Limit: 5})
		if err != nil {
			t.Fatalf("search %q: %v", q, err)
		}
		if len(results) == 0 || results[0].Observation.ID != o.ID || results[0].Score <= 0 || results[0].Snippet == "" {
			t.Fatalf("search %q = %+v", q, results)
		}
	}
	results, err := store.Search(ctx, memory.SearchInput{Query: "数据库", AgentID: "default", Project: "mnemos", Tags: []string{"go"}, Limit: 5})
	if err != nil || len(results) != 1 {
		t.Fatalf("tag search = %v, %v", results, err)
	}
	results, err = store.Search(ctx, memory.SearchInput{Query: "数据库", AgentID: "default", Project: "mnemos", Tags: []string{"o"}, Limit: 5})
	if err != nil || len(results) != 0 {
		t.Fatalf("substring tag must not match: %v, %v", results, err)
	}
	vec, err := store.ListEmbeddings(ctx, memory.SearchInput{AgentID: "default", Project: "mnemos"})
	if err != nil || len(vec) != 1 || len(vec[0].Embedding) != 3 {
		t.Fatalf("list embeddings: %v %v", vec, err)
	}
	st, err := store.Stats(ctx)
	if err != nil || st.Observations != 1 || st.StorageBytes <= 0 {
		t.Fatalf("stats: %+v %v", st, err)
	}
	if _, err := os.Stat(db.path); err == nil {
		t.Fatalf("postgres mode must not create local sqlite path")
	}
	_ = fmt.Sprint()
}
