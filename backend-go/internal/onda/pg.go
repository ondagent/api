package onda

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

// PostgreSQL support is opt-in: ONDA_DB_BACKEND=postgres plus DATABASE_URL
// switches the process to this engine, and SQLite stays the default with its
// file, WAL and busy-timeout behaviour untouched.
//
// The schema is versioned in migrations/postgres/. Migrations are applied by
// `onda-api migrate` (or the importer), not by every boot: a serving process
// only refuses to start when the database is not at the expected version, so
// two replicas never race to alter the same schema.

// ExpectedPostgresSchemaVersion is the migration the binary was built for.
const ExpectedPostgresSchemaVersion = "0013_grants_quote_policy"

//go:embed migrations/postgres/*.sql
var pgMigrationsFS embed.FS

const pgMigrationsDir = "migrations/postgres"

// requiredPostgresTables is the object set initSchema guarantees on SQLite,
// including the paper-plan tables the plan schema adds at boot there.
var requiredPostgresTables = []string{
	"users", "sessions", "wallets", "quotes", "confirmations", "orders", "executions",
	"paper_ledger", "one_pending_per_user", "audit_log", "mcp_tokens", "oauth_clients",
	"oauth_grants", "oauth_codes", "oauth_tokens", "demo_users",
	"paper_plan_revisions", "paper_plan_proposals", "paper_plan_requests", "paper_plan_offers",
	"auth_tokens", "login_attempts", "daily_limit_usage", "wallet_challenges",
	"address_book", "deposit_events", "transfers", "asset_catalog", "quote_policy",
	"one_owner_per_wallet_address",
}

// OpenPg opens the shared PostgreSQL backend. It pings, optionally migrates,
// and fails closed when the schema is not the version this binary expects.
func OpenPg(dsn string, cfg *Config) (*DB, error) {
	db, err := openPgPool(dsn, cfg)
	if err != nil {
		return nil, err
	}
	if cfg.PGAutoMigrate {
		if _, err := ApplyPostgresMigrations(db); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	if err := db.VerifyPostgresSchema(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// OpenPgMigratable opens the pool without validating the schema version, for
// `onda-api migrate`: a database that is behind is exactly the case a
// migration exists for.
func OpenPgMigratable(dsn string, cfg *Config) (*DB, error) {
	return openPgPool(dsn, cfg)
}

func openPgPool(dsn string, cfg *Config) (*DB, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, errors.New("postgres backend selected but DATABASE_URL is empty")
	}
	if cfg == nil {
		cfg = DefaultConfig()
	}
	sqldb, err := sql.Open("pgx", dsn)
	if err != nil {
		if cfg.Env == envStaging {
			return nil, errors.New("staging postgres config rejected")
		}
		return nil, err
	}
	maxOpen := cfg.PGMaxOpenConns
	if maxOpen <= 0 {
		maxOpen = 10
	}
	sqldb.SetMaxOpenConns(maxOpen)
	sqldb.SetMaxIdleConns(max(1, min(cfg.PGMaxIdleConns, maxOpen)))
	if cfg.PGConnMaxLifetimeMs > 0 {
		sqldb.SetConnMaxLifetime(time.Duration(cfg.PGConnMaxLifetimeMs) * time.Millisecond)
	}
	if err := sqldb.Ping(); err != nil {
		_ = sqldb.Close()
		if cfg.Env == envStaging {
			return nil, errors.New("staging postgres unreachable")
		}
		return nil, fmt.Errorf("postgres unreachable: %w", err)
	}
	fmt.Printf("[db] postgres backend connected (max open conns %d)\n", maxOpen)
	return &DB{DB: sqldb, cfg: cfg, dialect: DialectPostgres}, nil
}

// VerifyPostgresSchema checks the applied version and that every table the
// application queries exists, without changing anything.
func (db *DB) VerifyPostgresSchema() error {
	version, _, err := PostgresSchemaState(db)
	if err != nil {
		return err
	}
	if version != ExpectedPostgresSchemaVersion {
		return fmt.Errorf("postgres schema is at %q, this binary expects %q: run `onda-api migrate` before serving", version, ExpectedPostgresSchemaVersion)
	}
	rows, err := db.DB.Query("SELECT table_name FROM information_schema.tables WHERE table_schema=current_schema()")
	if err != nil {
		return err
	}
	defer rows.Close()
	present := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err == nil {
			present[n] = true
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	var missing []string
	for _, t := range requiredPostgresTables {
		if strings.HasPrefix(t, "one_") {
			var n int
			if err := db.DB.QueryRow("SELECT COUNT(*) FROM pg_indexes WHERE schemaname=current_schema() AND indexname=$1", t).Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				missing = append(missing, t+" (index)")
			}
			continue
		}
		if !present[t] {
			missing = append(missing, t)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("postgres schema is missing %s: run `onda-api migrate`", strings.Join(missing, ", "))
	}
	return nil
}

// PostgresSchemaState returns the newest applied migration, its checksum and
// whether any migration has been applied at all.
func PostgresSchemaState(db *DB) (version, checksum string, err error) {
	var n int
	if err := db.DB.QueryRow("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=current_schema() AND table_name='schema_migrations'").Scan(&n); err != nil {
		return "", "", err
	}
	if n == 0 {
		return "", "", nil
	}
	err = db.DB.QueryRow("SELECT version, checksum FROM schema_migrations ORDER BY version DESC LIMIT 1").Scan(&version, &checksum)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	return version, checksum, err
}

// ApplyPostgresMigrations applies every pending migration in one transaction
// each, under an advisory lock, and returns the versions it applied. It is
// idempotent: an already-applied version is verified by checksum instead of
// being re-run, and a checksum drift fails loudly.
func ApplyPostgresMigrations(db *DB) ([]string, error) {
	if _, err := db.DB.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations(
		version TEXT PRIMARY KEY, checksum TEXT NOT NULL, applied_at TEXT NOT NULL)`); err != nil {
		return nil, err
	}
	entries, err := fs.ReadDir(pgMigrationsFS, pgMigrationsDir)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		// A .down.sql file is the documented revert of its migration, not a
		// migration: the runner must never apply it on the way up.
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") && !strings.HasSuffix(e.Name(), ".down.sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	applied := []string{}
	for _, name := range names {
		body, err := fs.ReadFile(pgMigrationsFS, pgMigrationsDir+"/"+name)
		if err != nil {
			return applied, err
		}
		sum := sha256.Sum256(body)
		checksum := hex.EncodeToString(sum[:])
		// The version is the file's stem: 0001_init.sql becomes 0001_init.
		version := strings.TrimSuffix(name, ".sql")
		var existing string
		err = db.DB.QueryRow("SELECT checksum FROM schema_migrations WHERE version=$1", version).Scan(&existing)
		if err == nil {
			if existing != checksum {
				return applied, fmt.Errorf("migration %s was already applied with a different checksum", name)
			}
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return applied, err
		}
		tx, err := db.DB.BeginTx(context.Background(), nil)
		if err != nil {
			return applied, err
		}
		if _, err := tx.Exec("SELECT pg_advisory_xact_lock($1)", auditLockKey+1); err != nil {
			_ = tx.Rollback()
			return applied, err
		}
		// 0012_grants needs to know which role serves the application. It reads
		// it back with current_setting, and SET LOCAL keeps it inside this
		// transaction so the pool's other connections never see it and the
		// migration's checksum stays independent of the environment.
		if role := strings.TrimSpace(db.cfgAppRole()); isPgIdentifier(role) {
			if _, err := tx.Exec("SET LOCAL onda.app_role = '" + role + "'"); err != nil {
				_ = tx.Rollback()
				return applied, err
			}
		}
		for _, stmt := range splitSQLStatements(string(body)) {
			if _, err := tx.Exec(stmt); err != nil {
				_ = tx.Rollback()
				return applied, fmt.Errorf("migration %s: %w", name, err)
			}
		}
		if _, err := tx.Exec("INSERT INTO schema_migrations(version,checksum,applied_at) VALUES($1,$2,$3)", version, checksum, NowIso()); err != nil {
			_ = tx.Rollback()
			return applied, err
		}
		if err := tx.Commit(); err != nil {
			return applied, err
		}
		applied = append(applied, version)
	}
	return applied, nil
}

// cfgAppRole is the runtime role migration 0012_grants gives privileges to.
func (db *DB) cfgAppRole() string {
	if db.cfg != nil && strings.TrimSpace(db.cfg.AppRole) != "" {
		return strings.TrimSpace(db.cfg.AppRole)
	}
	return "onda_app"
}

var pgIdentifierRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// isPgIdentifier keeps a role name safe to inline in SET LOCAL; anything else is
// skipped, and the migration falls back to its own default.
func isPgIdentifier(s string) bool { return pgIdentifierRe.MatchString(s) }

// splitSQLStatements splits a migration file on top-level semicolons so each
// statement can run through the extended protocol individually. Line comments,
// single-quoted literals and dollar-quoted bodies ($$ or $tag$) are respected,
// so a DO block with its own semicolons stays one statement.
func splitSQLStatements(body string) []string {
	var out []string
	var cur strings.Builder
	inStr := false
	dollarTag := ""
	for i := 0; i < len(body); i++ {
		c := body[i]
		if dollarTag != "" {
			if c == '$' && strings.HasPrefix(body[i:], dollarTag) {
				cur.WriteString(dollarTag)
				i += len(dollarTag) - 1
				dollarTag = ""
				continue
			}
			cur.WriteByte(c)
			continue
		}
		if inStr {
			cur.WriteByte(c)
			if c == '\'' {
				if i+1 < len(body) && body[i+1] == '\'' {
					cur.WriteByte('\'')
					i++
					continue
				}
				inStr = false
			}
			continue
		}
		if c == '$' {
			if tag, ok := dollarQuoteTagAt(body, i); ok {
				dollarTag = tag
				cur.WriteString(tag)
				i += len(tag) - 1
				continue
			}
		}
		if c == '\'' {
			inStr = true
			cur.WriteByte(c)
			continue
		}
		if c == '-' && i+1 < len(body) && body[i+1] == '-' {
			for i < len(body) && body[i] != '\n' {
				i++
			}
			cur.WriteByte('\n')
			continue
		}
		if c == ';' {
			if s := strings.TrimSpace(cur.String()); s != "" {
				out = append(out, s)
			}
			cur.Reset()
			continue
		}
		cur.WriteByte(c)
	}
	if s := strings.TrimSpace(cur.String()); s != "" {
		out = append(out, s)
	}
	return out
}

// dollarQuoteTagAt reports the opening tag of a dollar-quoted string at i: "$$"
// or "$name$" with name made of letters, digits and underscores and not starting
// with a digit. PostgreSQL treats any such tag as a literal delimiter.
func dollarQuoteTagAt(body string, i int) (string, bool) {
	j := i + 1
	for j < len(body) {
		c := body[j]
		if c == '$' {
			return body[i : j+1], true
		}
		if !(c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (j > i+1 && c >= '0' && c <= '9')) {
			return "", false
		}
		j++
	}
	return "", false
}
