package storage

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type dualBackend struct {
	t          *testing.T
	kind       driverKind
	sqlitePath string
	pgSchema   string
	pgDatabase string
	pgDSN      string
	admin      *sql.DB
}

func newDualBackend(t *testing.T) *dualBackend {
	t.Helper()
	if dsn := strings.TrimSpace(os.Getenv("MNEMOS_PG_TEST_DSN")); dsn != "" {
		buf := make([]byte, 5)
		_, _ = rand.Read(buf)
		schema := "d_" + hex.EncodeToString(buf)
		admin, err := sql.Open("pgx", dsn)
		if err != nil {
			t.Fatalf("open pg admin: %v", err)
		}
		if _, err := admin.ExecContext(context.Background(), `CREATE SCHEMA `+schema); err != nil {
			_ = admin.Close()
			t.Fatalf("create dual schema: %v", err)
		}
		t.Cleanup(func() {
			_, _ = admin.ExecContext(context.Background(), `DROP SCHEMA IF EXISTS `+schema+` CASCADE`)
			_ = admin.Close()
		})
		wantDB := pgCurrentDatabase(t, dsn)
		return &dualBackend{t: t, kind: driverPostgres, pgSchema: schema, pgDatabase: wantDB, pgDSN: pgSchemaDSN(t, dsn, schema), admin: admin}
	}
	return &dualBackend{t: t, kind: driverSQLite, sqlitePath: filepath.Join(t.TempDir(), "dual.db")}
}

func (b *dualBackend) name() string {
	if b.kind == driverPostgres {
		return "postgres"
	}
	return "sqlite"
}

func (b *dualBackend) open() *DB {
	b.t.Helper()
	return b.openOptions(Options{})
}

func (b *dualBackend) openOptions(opts Options) *DB {
	b.t.Helper()
	var (
		db  *DB
		err error
	)
	if b.kind == driverPostgres {
		opts.Driver = "postgres"
		opts.DSN = b.pgDSN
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
		db, err = openPostgresTest(b.t, opts, b.pgDatabase, b.pgSchema)
	} else {
		db, err = Open(context.Background(), b.sqlitePath)
	}
	if err != nil {
		b.t.Fatalf("open %s: %v", b.name(), err)
	}
	b.t.Cleanup(func() { _ = db.Close() })
	return db
}
