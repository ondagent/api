package onda

import (
	crand "crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// The grants migration is the one thing the PostgreSQL rehearsal cannot prove
// with a single role: it exists because production migrates as the table owner
// and serves as a different role. These tests create both roles for real, run
// the migrations as the owner, and then ask PostgreSQL whether the runtime role
// can do its job — and whether it can do anything else.

func TestSplitSQLStatementsRespectsDollarQuoting(t *testing.T) {
	body := `-- comentario; con punto y coma
CREATE TABLE a (id TEXT);
DO $grants$
BEGIN
    RAISE NOTICE 'uno; dos';
    EXECUTE format('GRANT SELECT ON t TO %I', 'x');
END
$grants$;
SELECT 'a; b';
`
	stmts := splitSQLStatements(body)
	if len(stmts) != 3 {
		t.Fatalf("statements = %d, want 3: %q", len(stmts), stmts)
	}
	if !strings.HasPrefix(stmts[0], "CREATE TABLE a") {
		t.Fatalf("first statement = %q", stmts[0])
	}
	if !strings.HasPrefix(stmts[1], "DO $grants$") || !strings.HasSuffix(strings.TrimSpace(stmts[1]), "$grants$") {
		t.Fatalf("dollar-quoted block was split: %q", stmts[1])
	}
	if stmts[2] != "SELECT 'a; b'" {
		t.Fatalf("literal with semicolon = %q", stmts[2])
	}
}

// grantsFixture is a throwaway database with two roles: the owner that migrates
// and the runtime role that serves. Everything is dropped at the end.
type grantsFixture struct {
	admin     *sql.DB
	ownerRole string
	appRole   string
	dbName    string
	ownerDSN  string
	appDSN    string
}

func newGrantsFixture(t *testing.T) *grantsFixture {
	t.Helper()
	base := requirePg(t)
	admin, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatalf("open rehearsal server: %v", err)
	}
	admin.SetMaxOpenConns(1)
	suffix := randomSuffix(t)
	f := &grantsFixture{
		admin:     admin,
		ownerRole: "onda_owner_" + suffix,
		appRole:   "onda_app_" + suffix,
		dbName:    "onda_grants_" + suffix,
	}
	password := "pw_" + suffix
	execAdmin(t, admin, fmt.Sprintf(`CREATE ROLE %q LOGIN PASSWORD '%s'`, f.ownerRole, password))
	execAdmin(t, admin, fmt.Sprintf(`CREATE ROLE %q LOGIN PASSWORD '%s'`, f.appRole, password))
	execAdmin(t, admin, fmt.Sprintf(`CREATE DATABASE %q OWNER %q`, f.dbName, f.ownerRole))
	t.Cleanup(func() {
		_, _ = admin.Exec(`DROP DATABASE IF EXISTS ` + quoteIdent(f.dbName) + ` WITH (FORCE)`)
		_, _ = admin.Exec(`DROP ROLE IF EXISTS ` + quoteIdent(f.appRole))
		_, _ = admin.Exec(`DROP ROLE IF EXISTS ` + quoteIdent(f.ownerRole))
		_ = admin.Close()
	})
	f.ownerDSN = dsnForRole(t, base, f.dbName, f.ownerRole, password)
	f.appDSN = dsnForRole(t, base, f.dbName, f.appRole, password)
	return f
}

// migrateAsOwner runs every migration through the real runner, as the owner.
func (f *grantsFixture) migrateAsOwner(t *testing.T) {
	t.Helper()
	cfg := DefaultConfig()
	cfg.AppRole = f.appRole
	owner, err := OpenPgMigratable(f.ownerDSN, cfg)
	if err != nil {
		t.Fatalf("open as owner: %v", err)
	}
	defer owner.Close()
	if _, err := ApplyPostgresMigrations(owner); err != nil {
		t.Fatalf("migrate as owner: %v", err)
	}
}

func (f *grantsFixture) ownerPool(t *testing.T) *DB {
	t.Helper()
	cfg := DefaultConfig()
	cfg.AppRole = f.appRole
	pool, err := OpenPgMigratable(f.ownerDSN, cfg)
	if err != nil {
		t.Fatalf("open owner pool: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	return pool
}

func (f *grantsFixture) appPool(t *testing.T) *DB {
	t.Helper()
	pool, err := OpenPgMigratable(f.appDSN, DefaultConfig())
	if err != nil {
		t.Fatalf("open app pool: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	return pool
}

func TestGrantsMigrationTwoRoles(t *testing.T) {
	f := newGrantsFixture(t)
	f.migrateAsOwner(t)
	owner := f.ownerPool(t)
	app := f.appPool(t)

	// A table the runtime role must not reach: the migration's own ledger.
	// Listing it here is deliberate — it is the "objeto ajeno" of the matrix.
	if _, err := app.DB.Exec("SELECT COUNT(*) FROM migration_grant_audit"); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("el rol runtime puede leer migration_grant_audit (la migración abrió una tabla ajena): %v", err)
	}

	// schema_migrations: lectura sí, escritura no.
	var n int
	if err := app.QueryRow("SELECT COUNT(*) FROM schema_migrations").Scan(&n); err != nil {
		t.Fatalf("el rol runtime no puede leer schema_migrations: %v", err)
	}
	if n == 0 {
		t.Fatal("schema_migrations vacía para el rol runtime")
	}
	for _, stmt := range []string{
		"INSERT INTO schema_migrations(version,checksum,applied_at) VALUES('9999_x','x','x')",
		"UPDATE schema_migrations SET checksum='x' WHERE version='0012_grants'",
		"DELETE FROM schema_migrations WHERE version='0012_grants'",
	} {
		if _, err := app.DB.Exec(stmt); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Fatalf("%q debía fallar con permission denied, got %v", stmt, err)
		}
	}

	// La matriz concede lo que la app usa: DML en address_book (S I U D).
	if _, err := app.DB.Exec(`INSERT INTO address_book(id,user_id,address,label,network,created_at) VALUES('ab-1','u-1','addr','casa','solana','2026-12-02T00:00:00.000Z')`); err != nil {
		t.Fatalf("el rol runtime no puede insertar en address_book: %v", err)
	}
	if _, err := app.DB.Exec(`UPDATE address_book SET label='trabajo' WHERE id='ab-1'`); err != nil {
		t.Fatalf("el rol runtime no puede actualizar address_book: %v", err)
	}
	if _, err := app.DB.Exec(`DELETE FROM address_book WHERE id='ab-1'`); err != nil {
		t.Fatalf("el rol runtime no puede borrar en address_book: %v", err)
	}

	// audit_log entra en la matriz como SELECT, INSERT.
	if _, err := app.DB.Exec(`INSERT INTO audit_log(id,event,prev_hash,record_hash,created_at) VALUES('al-1','created','GENESIS','h1','2026-12-02T00:00:00.000Z')`); err != nil {
		t.Fatalf("el rol runtime no puede insertar en audit_log: %v", err)
	}
	var events int
	if err := app.QueryRow("SELECT COUNT(*) FROM audit_log").Scan(&events); err != nil {
		t.Fatalf("el rol runtime no puede leer audit_log: %v", err)
	}

	// Las secuencias de las tablas que inserta necesitan USAGE, no SELECT.
	var has bool
	if err := owner.QueryRow("SELECT has_sequence_privilege($1, 'public.confirmations_seq_seq', 'USAGE')", f.appRole).Scan(&has); err != nil {
		t.Fatalf("has_sequence_privilege: %v", err)
	}
	if !has {
		t.Fatal("el rol runtime no tiene USAGE en confirmations_seq_seq")
	}
	if err := owner.QueryRow("SELECT has_sequence_privilege($1, 'public.confirmations_seq_seq', 'SELECT')", f.appRole).Scan(&has); err != nil {
		t.Fatalf("has_sequence_privilege SELECT: %v", err)
	}
	if has {
		t.Fatal("el rol runtime tiene SELECT en confirmations_seq_seq: la matriz pide sólo USAGE")
	}
}

// TestGrantsMigrationServesTheApp is the end-to-end proof Infra asked for: the
// application starts as the runtime role and the two routes that touch the
// database answer 201 instead of a 42501 permission error.
func TestGrantsMigrationServesTheApp(t *testing.T) {
	f := newGrantsFixture(t)
	f.migrateAsOwner(t)

	cfg := DefaultConfig()
	cfg.Backend = DialectPostgres
	cfg.DatabaseURL = f.appDSN
	cfg.PGAutoMigrate = false
	cfg.DemoModeEnabled = true
	app, err := New(cfg, f.appDSN, nil)
	if err != nil {
		t.Fatalf("la app no arranca con el rol runtime: %v", err)
	}
	defer app.Close()
	srv := httptest.NewServer(app.Handler())
	defer srv.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	res, err := client.Post(srv.URL+"/api/v1/demo/session", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("POST /api/v1/demo/session: %v", err)
	}
	body, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != 201 {
		t.Fatalf("POST /api/v1/demo/session = %d %s", res.StatusCode, body)
	}
	var session struct {
		CSRFToken string `json:"csrfToken"`
	}
	if err := json.Unmarshal(body, &session); err != nil || session.CSRFToken == "" {
		t.Fatalf("demo/session sin csrfToken: %s", body)
	}

	req, _ := http.NewRequest("POST", srv.URL+"/api/v1/wallets", strings.NewReader(`{}`))
	req.Header.Set("content-type", "application/json")
	req.Header.Set("x-csrf-token", session.CSRFToken)
	res, err = client.Do(req)
	if err != nil {
		t.Fatalf("POST /api/v1/wallets: %v", err)
	}
	body, _ = io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != 201 {
		t.Fatalf("POST /api/v1/wallets = %d %s", res.StatusCode, body)
	}
	if strings.Contains(string(body), "42501") {
		t.Fatalf("POST /api/v1/wallets respondió un error de permisos: %s", body)
	}
}

// TestGrantsMigrationDownKeepsPreexisting covers the down: it must return only
// what 0012 granted, leave a privilege that was already there, and not block a
// second migrate.
func TestGrantsMigrationDownKeepsPreexisting(t *testing.T) {
	f := newGrantsFixture(t)
	f.migrateAsOwner(t)
	owner := f.ownerPool(t)

	// A privilege the runtime role already had before 0012 touched it: the down
	// must leave it alone even though the matrix grants the same bit.
	if _, err := owner.DB.Exec(`REVOKE SELECT ON TABLE users FROM ` + quoteIdent(f.appRole)); err != nil {
		t.Fatalf("revoke SELECT users: %v", err)
	}
	if _, err := owner.DB.Exec(`GRANT SELECT ON TABLE users TO ` + quoteIdent(f.appRole)); err != nil {
		t.Fatalf("grant SELECT users: %v", err)
	}
	// Drop the ledger rows for what we just re-created by hand, so the only
	// evidence of SELECT on users is the preexisting grant.
	if _, err := owner.DB.Exec(`DELETE FROM migration_grant_audit WHERE migration='0012_grants' AND object_name='users' AND privilege='SELECT'`); err != nil {
		t.Fatalf("clean ledger row: %v", err)
	}

	runMigrationBody(t, owner, "0012_grants.down.sql", f.appRole)

	var has bool
	if err := owner.QueryRow("SELECT has_table_privilege($1, 'public.users', 'SELECT')", f.appRole).Scan(&has); err != nil {
		t.Fatalf("has_table_privilege: %v", err)
	}
	if !has {
		t.Fatal("el down quitó un permiso que existía antes de 0012")
	}
	if err := owner.QueryRow("SELECT has_table_privilege($1, 'public.confirmations', 'UPDATE')", f.appRole).Scan(&has); err != nil {
		t.Fatalf("has_table_privilege: %v", err)
	}
	if has {
		t.Fatal("el down dejó colgado un permiso que 0012 concedió")
	}
	// Y el esquema vuelve a 0011: la tabla que creó el up ya no está.
	if err := owner.QueryRow("SELECT to_regclass('public.migration_grant_audit') IS NULL").Scan(&has); err != nil {
		t.Fatalf("to_regclass: %v", err)
	}
	if !has {
		t.Fatal("el down no borró migration_grant_audit")
	}

	// Un segundo migrate no se bloquea: la 0012 se aplica de nuevo completa.
	if _, err := owner.DB.Exec(`DELETE FROM schema_migrations WHERE version='0012_grants'`); err != nil {
		t.Fatalf("clear version: %v", err)
	}
	runMigrationBody(t, owner, "0012_grants.sql", f.appRole)
	if err := owner.QueryRow("SELECT has_table_privilege($1, 'public.confirmations', 'UPDATE')", f.appRole).Scan(&has); err != nil {
		t.Fatalf("has_table_privilege after re-up: %v", err)
	}
	if !has {
		t.Fatal("volver a aplicar 0012 no restituyó los permisos")
	}
	if err := owner.QueryRow("SELECT to_regclass('public.migration_grant_audit') IS NOT NULL").Scan(&has); err != nil {
		t.Fatalf("to_regclass after re-up: %v", err)
	}
	if !has {
		t.Fatal("volver a aplicar 0012 no recreó migration_grant_audit")
	}
}

// runMigrationBody applies one migration file by hand, pinning the runtime role
// in the same transaction the way the runner does with SET LOCAL.
func runMigrationBody(t *testing.T, pool *DB, file, appRole string) {
	t.Helper()
	body, err := pgMigrationsFS.ReadFile(pgMigrationsDir + "/" + file)
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	tx, err := pool.DB.Begin()
	if err != nil {
		t.Fatalf("begin %s: %v", file, err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec("SET LOCAL onda.app_role = '" + appRole + "'"); err != nil {
		t.Fatalf("pin role %s: %v", file, err)
	}
	for _, stmt := range splitSQLStatements(string(body)) {
		if _, err := tx.Exec(stmt); err != nil {
			t.Fatalf("%s: %v (%q)", file, err, stmt)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit %s: %v", file, err)
	}
}

func execAdmin(t *testing.T, db *sql.DB, stmt string) {
	t.Helper()
	if _, err := db.Exec(stmt); err != nil {
		t.Fatalf("%s: %v", stmt, err)
	}
}

func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func randomSuffix(t *testing.T) string {
	t.Helper()
	var b [6]byte
	if _, err := crand.Read(b[:]); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return fmt.Sprintf("%x", b)
}

// dsnForRole swaps the user, password and database of the rehearsal URL.
func dsnForRole(t *testing.T, base, dbName, role, password string) string {
	t.Helper()
	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("parse %s: %v", base, err)
	}
	u.User = url.UserPassword(role, password)
	u.Path = "/" + dbName
	return u.String()
}
