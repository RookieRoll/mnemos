package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// Default PostgreSQL connection-pool settings.
const (
	DefaultPGMaxOpenConns        = 8
	DefaultPGMaxIdleConns        = 2
	DefaultPGConnMaxLifetime     = 30 * time.Minute
	DefaultPGConnectTimeout      = 5 * time.Second
	DefaultPGMaintenanceMaxConns = 2
)

// Options selects and configures a storage backend. A zero Driver means
// SQLite, preserving the single-file default.
type Options struct {
	Driver          string
	Path            string
	DSN             string
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
	ConnectTimeout  time.Duration
	DisablePGTrgm   bool
}

// ResolvePostgresDSN applies the environment override: MNEMOS_PG_DSN wins over
// the configured value.
func ResolvePostgresDSN(configured string) string {
	if env := strings.TrimSpace(os.Getenv("MNEMOS_PG_DSN")); env != "" {
		return env
	}
	return strings.TrimSpace(configured)
}

// OpenConfigured opens the backend selected by opts. PostgreSQL failures are
// fail-closed: there is no fallback to SQLite and no local file or directory is
// created in PostgreSQL mode.
func OpenConfigured(ctx context.Context, opts Options) (*DB, error) {
	driverName := strings.ToLower(strings.TrimSpace(opts.Driver))
	if driverName == "" {
		driverName = string(driverSQLite)
	}
	switch driverName {
	case string(driverSQLite):
		return Open(ctx, opts.Path)
	case string(driverPostgres):
		return openPostgres(ctx, opts)
	default:
		return nil, fmt.Errorf("storage: unsupported driver %q", driverName)
	}
}

func openPostgres(ctx context.Context, opts Options) (*DB, error) {
	return openPostgresResolved(ctx, opts, ResolvePostgresDSN(opts.DSN))
}

func openPostgresResolved(ctx context.Context, opts Options, dsn string) (*DB, error) {
	if dsn == "" {
		return nil, fmt.Errorf("storage: postgres dsn is empty")
	}
	if opts.MaxOpenConns <= 0 {
		opts.MaxOpenConns = DefaultPGMaxOpenConns
	}
	if opts.MaxIdleConns < 0 {
		opts.MaxIdleConns = DefaultPGMaxIdleConns
	} else if opts.MaxIdleConns == 0 {
		opts.MaxIdleConns = DefaultPGMaxIdleConns
	}
	if opts.MaxIdleConns > opts.MaxOpenConns {
		opts.MaxIdleConns = opts.MaxOpenConns
	}
	if opts.ConnMaxLifetime <= 0 {
		opts.ConnMaxLifetime = DefaultPGConnMaxLifetime
	}
	if opts.ConnectTimeout <= 0 {
		opts.ConnectTimeout = DefaultPGConnectTimeout
	}

	openPool := func(maxOpen, maxIdle int) (*sql.DB, error) {
		cfg, err := pgx.ParseConfig(dsn)
		if err != nil {
			return nil, fmt.Errorf("storage: parse postgres dsn: %w", scrubSecret(err, dsn))
		}
		db := sql.OpenDB(rebindConnector{base: stdlib.GetConnector(*cfg)})
		db.SetMaxOpenConns(maxOpen)
		db.SetMaxIdleConns(maxIdle)
		db.SetConnMaxLifetime(opts.ConnMaxLifetime)
		pingCtx, cancel := context.WithTimeout(ctx, opts.ConnectTimeout)
		defer cancel()
		if err := db.PingContext(pingCtx); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("storage: postgres ping: %w", scrubSecret(err, dsn))
		}
		return db, nil
	}

	sqlDB, err := openPool(opts.MaxOpenConns, opts.MaxIdleConns)
	if err != nil {
		return nil, err
	}
	if err := migratePostgres(ctx, sqlDB); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("storage: postgres migrate: %w", scrubSecret(err, dsn))
	}
	trgm := false
	if !opts.DisablePGTrgm {
		trgm = enablePGTrgm(ctx, sqlDB)
	}

	maintDB, err := openPool(DefaultPGMaintenanceMaxConns, 1)
	if err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	return &DB{
		sql:         &dbHandle{DB: sqlDB, kind: driverPostgres, trgm: trgm},
		maintenance: &dbHandle{DB: maintDB, kind: driverPostgres, trgm: trgm},
	}, nil
}

func enablePGTrgm(ctx context.Context, db *sql.DB) bool {
	var available bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_available_extensions WHERE name='pg_trgm')`).Scan(&available); err != nil || !available {
		return false
	}
	if _, err := db.ExecContext(ctx, `CREATE EXTENSION IF NOT EXISTS pg_trgm`); err != nil {
		return false
	}
	for _, stmt := range []string{
		`CREATE INDEX IF NOT EXISTS idx_obs_title_trgm ON observations USING gin (title gin_trgm_ops)`,
		`CREATE INDEX IF NOT EXISTS idx_obs_content_trgm ON observations USING gin (content gin_trgm_ops)`,
		`CREATE INDEX IF NOT EXISTS idx_skills_name_trgm ON skills USING gin (name gin_trgm_ops)`,
		`CREATE INDEX IF NOT EXISTS idx_skills_description_trgm ON skills USING gin (description gin_trgm_ops)`,
		`CREATE INDEX IF NOT EXISTS idx_skills_procedure_trgm ON skills USING gin (procedure gin_trgm_ops)`,
		`CREATE INDEX IF NOT EXISTS idx_native_name_trgm ON native_docs USING gin (name gin_trgm_ops)`,
		`CREATE INDEX IF NOT EXISTS idx_native_description_trgm ON native_docs USING gin (description gin_trgm_ops)`,
		`CREATE INDEX IF NOT EXISTS idx_native_body_trgm ON native_docs USING gin (body gin_trgm_ops)`,
		`CREATE INDEX IF NOT EXISTS idx_obs_search_trgm ON observations USING gin ((title || ' ' || content || ' ' || tags::text) gin_trgm_ops) WITH (fastupdate = off)`,
		`CREATE INDEX IF NOT EXISTS idx_skills_search_trgm ON skills USING gin ((name || ' ' || description || ' ' || procedure || ' ' || tags::text) gin_trgm_ops) WITH (fastupdate = off)`,
		`CREATE INDEX IF NOT EXISTS idx_native_search_trgm ON native_docs USING gin ((name || ' ' || description || ' ' || body) gin_trgm_ops) WITH (fastupdate = off)`,
		`CREATE INDEX IF NOT EXISTS idx_obs_search_expanded_trgm ON observations USING gin (regexp_replace((title || ' ' || content || ' ' || tags::text), '(.|\n)', '\1\1\1', 'g') gin_trgm_ops) WITH (fastupdate = off)`,
		`CREATE INDEX IF NOT EXISTS idx_skills_search_expanded_trgm ON skills USING gin (regexp_replace((name || ' ' || description || ' ' || procedure || ' ' || tags::text), '(.|\n)', '\1\1\1', 'g') gin_trgm_ops) WITH (fastupdate = off)`,
		`CREATE INDEX IF NOT EXISTS idx_native_search_expanded_trgm ON native_docs USING gin (regexp_replace((name || ' ' || description || ' ' || body), '(.|\n)', '\1\1\1', 'g') gin_trgm_ops) WITH (fastupdate = off)`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return false
		}
	}
	// Keep the baseline search_vector GIN indexes out of fastupdate mode so
	// bulk loads do not leave a pending list that makes BitmapOr scans slow.
	for _, stmt := range []string{
		`ALTER INDEX IF EXISTS idx_obs_search_vector SET (fastupdate = off)`,
		`ALTER INDEX IF EXISTS idx_skills_search_vector SET (fastupdate = off)`,
		`ALTER INDEX IF EXISTS idx_native_docs_search_vector SET (fastupdate = off)`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return false
		}
	}
	return true
}

// OpenPostgresReadOnly opens an independent read-only PostgreSQL pool. It
// never runs migrations or creates extensions/indexes; callers use it for
// diagnostics such as review-evidence that must not mutate the database.
func OpenPostgresReadOnly(ctx context.Context, opts Options) (*sql.DB, error) {
	dsn := ResolvePostgresDSN(opts.DSN)
	if dsn == "" {
		return nil, fmt.Errorf("storage: postgres dsn is empty")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("storage: parse postgres dsn: %w", scrubSecret(err, dsn))
	}
	if cfg.RuntimeParams == nil {
		cfg.RuntimeParams = map[string]string{}
	}
	cfg.RuntimeParams["default_transaction_read_only"] = "on"
	timeout := opts.ConnectTimeout
	if timeout <= 0 {
		timeout = DefaultPGConnectTimeout
	}
	db := sql.OpenDB(rebindConnector{base: stdlib.GetConnector(*cfg)})
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	pingCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("storage: postgres read-only ping: %w", scrubSecret(err, dsn))
	}
	return db, nil
}

// RedactDSN exposes credential-free target rendering for CLI diagnostics.
func RedactDSN(dsn string) string { return redactDSN(dsn) }

// ScrubDSNError removes credentials from an error before it reaches logs.
func ScrubDSNError(err error, dsn string) error { return scrubSecret(err, dsn) }

// redactDSN returns a credential-free description of a connection target for
// diagnostics and log lines.
func redactDSN(dsn string) string {
	dsn = strings.TrimSpace(dsn)
	if dsn == "" {
		return ""
	}
	if strings.Contains(dsn, "://") {
		u, err := url.Parse(dsn)
		if err == nil {
			return u.Scheme + "://" + u.Host + u.Path
		}
	}
	fields := strings.Fields(dsn)
	kept := make([]string, 0, len(fields))
	for _, f := range fields {
		key, _, ok := strings.Cut(f, "=")
		if !ok {
			continue
		}
		switch strings.ToLower(key) {
		case "password", "passfile", "sslpassword":
			kept = append(kept, key+"=***")
		case "host", "hostaddr", "port", "dbname", "sslmode":
			kept = append(kept, f)
		}
	}
	return "postgres(" + strings.Join(kept, " ") + ")"
}

func dsnSecrets(dsn string) []string {
	var secrets []string
	if strings.Contains(dsn, "://") {
		if u, err := url.Parse(dsn); err == nil {
			if u.User != nil {
				if pw, ok := u.User.Password(); ok && pw != "" {
					secrets = append(secrets, pw)
				}
			}
			for _, vals := range u.Query() {
				for _, v := range vals {
					if strings.Contains(v, "password=") {
						secrets = append(secrets, v)
					}
				}
			}
		}
	} else {
		for _, f := range strings.Fields(dsn) {
			if key, val, ok := strings.Cut(f, "="); ok && strings.EqualFold(key, "password") && val != "" {
				secrets = append(secrets, val)
			}
		}
	}
	return secrets
}

func scrubSecret(err error, dsn string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	changed := false
	for _, secret := range dsnSecrets(dsn) {
		if secret != "" && strings.Contains(msg, secret) {
			msg = strings.ReplaceAll(msg, secret, "***")
			changed = true
		}
	}
	if dsn != "" && strings.Contains(msg, dsn) {
		msg = strings.ReplaceAll(msg, dsn, redactDSN(dsn))
		changed = true
	}
	if !changed {
		return err
	}
	return errors.New(msg)
}

// rebindConnector wraps a pgx connector and translates SQLite-style question
// mark placeholders to PostgreSQL $N placeholders before execution.
type rebindConnector struct {
	base driver.Connector
}

func (c rebindConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.base.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &rebindConn{Conn: conn}, nil
}

func (c rebindConnector) Driver() driver.Driver { return c.base.Driver() }

type rebindConn struct {
	driver.Conn
}

func (c *rebindConn) Prepare(query string) (driver.Stmt, error) {
	return c.Conn.Prepare(rebindQuery(query))
}

func (c *rebindConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if pc, ok := c.Conn.(driver.ConnPrepareContext); ok {
		return pc.PrepareContext(ctx, rebindQuery(query))
	}
	return c.Conn.Prepare(rebindQuery(query))
}

func (c *rebindConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if ec, ok := c.Conn.(driver.ExecerContext); ok {
		return ec.ExecContext(ctx, rebindQuery(query), args)
	}
	return nil, driver.ErrSkip
}

func (c *rebindConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if qc, ok := c.Conn.(driver.QueryerContext); ok {
		return qc.QueryContext(ctx, rebindQuery(query), args)
	}
	return nil, driver.ErrSkip
}

func (c *rebindConn) Ping(ctx context.Context) error {
	if p, ok := c.Conn.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c *rebindConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if bt, ok := c.Conn.(driver.ConnBeginTx); ok {
		return bt.BeginTx(ctx, opts)
	}
	return c.Conn.Begin()
}

func (c *rebindConn) ResetSession(ctx context.Context) error {
	if r, ok := c.Conn.(driver.SessionResetter); ok {
		return r.ResetSession(ctx)
	}
	return nil
}

// CheckNamedValue normalizes Go timestamps to PostgreSQL's microsecond
// precision so stored values and Go-side comparisons stay aligned.
func (c *rebindConn) CheckNamedValue(nv *driver.NamedValue) error {
	if t, ok := nv.Value.(time.Time); ok {
		nv.Value = t.UTC().Truncate(time.Microsecond)
	}
	if nc, ok := c.Conn.(driver.NamedValueChecker); ok {
		return nc.CheckNamedValue(nv)
	}
	return nil
}

func rebindQuery(q string) string {
	if !strings.ContainsRune(q, '?') {
		return q
	}
	var b strings.Builder
	b.Grow(len(q) + 16)
	n := 0
	const (
		stateNormal = iota
		stateSingle
		stateDouble
		stateLineComment
		stateBlockComment
	)
	state := stateNormal
	for i := 0; i < len(q); i++ {
		ch := q[i]
		switch state {
		case stateLineComment:
			b.WriteByte(ch)
			if ch == '\n' {
				state = stateNormal
			}
			continue
		case stateBlockComment:
			b.WriteByte(ch)
			if ch == '*' && i+1 < len(q) && q[i+1] == '/' {
				b.WriteByte('/')
				i++
				state = stateNormal
			}
			continue
		case stateSingle:
			b.WriteByte(ch)
			if ch == '\'' {
				if i+1 < len(q) && q[i+1] == '\'' {
					b.WriteByte('\'')
					i++
				} else {
					state = stateNormal
				}
			}
			continue
		case stateDouble:
			b.WriteByte(ch)
			if ch == '"' {
				if i+1 < len(q) && q[i+1] == '"' {
					b.WriteByte('"')
					i++
				} else {
					state = stateNormal
				}
			}
			continue
		}
		switch ch {
		case '\'':
			state = stateSingle
			b.WriteByte(ch)
		case '"':
			state = stateDouble
			b.WriteByte(ch)
		case '-':
			if i+1 < len(q) && q[i+1] == '-' {
				state = stateLineComment
				b.WriteString("--")
				i++
			} else {
				b.WriteByte(ch)
			}
		case '/':
			if i+1 < len(q) && q[i+1] == '*' {
				state = stateBlockComment
				b.WriteString("/*")
				i++
			} else {
				b.WriteByte(ch)
			}
		case '?':
			n++
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(n))
		default:
			b.WriteByte(ch)
		}
	}
	return b.String()
}

//go:embed migrations_pg/*.sql
var pgMigrationsFS embed.FS

type pgMigration struct {
	version  int
	name     string
	sql      string
	checksum string
}

func loadPGMigrations() ([]pgMigration, error) {
	entries, err := fs.ReadDir(pgMigrationsFS, "migrations_pg")
	if err != nil {
		return nil, fmt.Errorf("read postgres migrations dir: %w", err)
	}
	out := make([]pgMigration, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		parts := strings.SplitN(strings.TrimSuffix(entry.Name(), ".sql"), "_", 2)
		if len(parts) < 2 {
			return nil, fmt.Errorf("malformed postgres migration filename %q", entry.Name())
		}
		version, err := strconv.Atoi(parts[0])
		if err != nil {
			return nil, fmt.Errorf("parse postgres migration version from %q: %w", entry.Name(), err)
		}
		body, err := fs.ReadFile(pgMigrationsFS, "migrations_pg/"+entry.Name())
		if err != nil {
			return nil, fmt.Errorf("read postgres migration %q: %w", entry.Name(), err)
		}
		sum := sha256.Sum256(body)
		out = append(out, pgMigration{
			version:  version,
			name:     parts[1],
			sql:      string(body),
			checksum: hex.EncodeToString(sum[:]),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].version < out[j].version })
	return out, nil
}

func migratePostgres(ctx context.Context, db *sql.DB) error {
	migrations, err := loadPGMigrations()
	if err != nil {
		return err
	}
	if len(migrations) == 0 {
		return fmt.Errorf("postgres migrations: none embedded")
	}
	if err := ensurePGLedger(ctx, db); err != nil {
		return err
	}
	applied, err := readPGLedger(ctx, db, migrations)
	if err != nil {
		return err
	}
	for _, m := range migrations {
		if applied[m.version] {
			continue
		}
		if err := applyPGMigration(ctx, db, m); err != nil {
			return fmt.Errorf("apply postgres migration %04d_%s: %w", m.version, m.name, err)
		}
	}
	return nil
}

const pgMigrationLockKey = "mnemos:pg_schema_migrations"

func ensurePGLedger(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin postgres migration ledger: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, pgMigrationLockKey); err != nil {
		return fmt.Errorf("lock postgres migration ledger: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS pg_schema_migrations (
		version INTEGER PRIMARY KEY,
		name TEXT NOT NULL,
		checksum TEXT NOT NULL,
		applied_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
	)`); err != nil {
		return fmt.Errorf("create pg_schema_migrations: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit postgres migration ledger: %w", err)
	}
	return nil
}

func readPGLedger(ctx context.Context, db *sql.DB, migrations []pgMigration) (map[int]bool, error) {
	known := make(map[int]pgMigration, len(migrations))
	for _, m := range migrations {
		known[m.version] = m
	}
	rows, err := db.QueryContext(ctx, `SELECT version, name, checksum FROM pg_schema_migrations ORDER BY version`)
	if err != nil {
		return nil, fmt.Errorf("select pg_schema_migrations: %w", err)
	}
	defer rows.Close()
	applied := make(map[int]bool)
	var versions []int
	for rows.Next() {
		var version int
		var name, checksum string
		if err := rows.Scan(&version, &name, &checksum); err != nil {
			return nil, fmt.Errorf("scan pg_schema_migrations: %w", err)
		}
		m, ok := known[version]
		if !ok {
			return nil, fmt.Errorf("postgres migration ledger: unknown version %d", version)
		}
		if name != m.name || checksum != m.checksum {
			return nil, fmt.Errorf("postgres migration ledger: corrupt record for version %d", version)
		}
		applied[version] = true
		versions = append(versions, version)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read pg_schema_migrations: %w", err)
	}
	// Applied versions must be a contiguous prefix of the known sequence.
	nextKnown := 0
	for _, version := range versions {
		if nextKnown >= len(migrations) || version != migrations[nextKnown].version {
			return nil, fmt.Errorf("postgres migration ledger: non-contiguous version %d", version)
		}
		nextKnown++
	}
	return applied, nil
}

func applyPGMigration(ctx context.Context, db *sql.DB, m pgMigration) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, pgMigrationLockKey); err != nil {
		return fmt.Errorf("lock migration: %w", err)
	}
	var already bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_schema_migrations WHERE version = $1)`, m.version).Scan(&already); err != nil {
		return fmt.Errorf("recheck migration version: %w", err)
	}
	if already {
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit skipped migration: %w", err)
		}
		return nil
	}
	for _, stmt := range splitSQLStatements(m.sql) {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("exec: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO pg_schema_migrations(version, name, checksum) VALUES ($1, $2, $3)`,
		m.version, m.name, m.checksum); err != nil {
		return fmt.Errorf("record migration version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// splitSQLStatements splits a PostgreSQL script on top-level semicolons,
// respecting quoted literals, dollar-quoted bodies and comments.
func splitSQLStatements(script string) []string {
	var out []string
	start := 0
	i := 0
	n := len(script)
	for i < n {
		c := script[i]
		switch {
		case c == '\'':
			i++
			for i < n {
				if script[i] == '\'' {
					if i+1 < n && script[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
		case c == '"':
			i++
			for i < n {
				if script[i] == '"' {
					if i+1 < n && script[i+1] == '"' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
		case c == '-' && i+1 < n && script[i+1] == '-':
			i += 2
			for i < n && script[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < n && script[i+1] == '*':
			i += 2
			for i+1 < n && !(script[i] == '*' && script[i+1] == '/') {
				i++
			}
			if i+1 < n {
				i += 2
			}
		case c == '$':
			j := i + 1
			for j < n && (script[j] == '_' || (script[j] >= 'a' && script[j] <= 'z') || (script[j] >= 'A' && script[j] <= 'Z') || (script[j] >= '0' && script[j] <= '9')) {
				j++
			}
			if j < n && script[j] == '$' {
				tag := script[i : j+1]
				end := strings.Index(script[j+1:], tag)
				if end < 0 {
					i = n
				} else {
					i = j + 1 + end + len(tag)
				}
			} else {
				i++
			}
		case c == ';':
			stmt := strings.TrimSpace(script[start:i])
			if stmt != "" {
				out = append(out, stmt)
			}
			i++
			start = i
		default:
			i++
		}
	}
	if stmt := strings.TrimSpace(script[start:]); stmt != "" {
		out = append(out, stmt)
	}
	return out
}
