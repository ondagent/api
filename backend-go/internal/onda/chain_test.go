package onda

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Parity anchors for the persisted formats: the audit chain and the
// confirmations chain are byte-level contracts with the Node implementation.
// testdata/seed-app.sqlite was written by Node (testdata/shadow/make-seed.mjs
// equivalent, see testdata/shadow/README.md) and must verify and extend here.

type fixturesFile struct {
	UserID                 string `json:"userId"`
	WalletID               string `json:"walletId"`
	QuoteID                string `json:"quoteId"`
	ConfirmationID         string `json:"confirmationId"`
	ConfirmationRecordHash string `json:"confirmationRecordHash"`
	AuditRows              int    `json:"auditRows"`
	PasswordHash           string `json:"passwordHash"`
	PasswordPlain          string `json:"passwordPlain"`
	JournalMode            string `json:"journalMode"`
}

func loadFixtures(t *testing.T) fixturesFile {
	t.Helper()
	data, err := os.ReadFile("../../testdata/fixtures.json")
	if err != nil {
		t.Fatalf("read fixtures: %v", err)
	}
	var f fixturesFile
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatalf("parse fixtures: %v", err)
	}
	return f
}

// copySeed gives each test its own writable DB copy.
func copySeed(t *testing.T) string {
	t.Helper()
	src, err := os.ReadFile("../../testdata/seed-app.sqlite")
	if err != nil {
		t.Fatalf("read seed: %v", err)
	}
	dst := filepath.Join(t.TempDir(), "app.sqlite")
	if err := os.WriteFile(dst, src, 0o644); err != nil {
		t.Fatalf("write seed copy: %v", err)
	}
	return dst
}

func TestAuditChainFromNodeVerifiesAndExtends(t *testing.T) {
	fx := loadFixtures(t)
	path := copySeed(t)
	cfg := DefaultConfig()
	db, err := OpenDb(path, cfg)
	if err != nil {
		t.Fatalf("open Node seed: %v", err)
	}
	defer db.Close()

	if !VerifyAuditChain(db) {
		t.Fatal("Node-written audit chain did not verify in Go")
	}
	rows := db.AllRows("SELECT * FROM audit_log ORDER BY rowid ASC")
	if len(rows) != fx.AuditRows {
		t.Fatalf("audit rows = %d, want %d", len(rows), fx.AuditRows)
	}
	// The confirmation chain head written by Node must be reproduced by Go's
	// hash function over ordered JSON.
	conf := db.GetRow("SELECT record_hash FROM confirmations WHERE id=?", fx.ConfirmationID)
	if conf == nil || conf.Str("record_hash") != fx.ConfirmationRecordHash {
		t.Fatalf("confirmation record_hash mismatch: got %v want %s", conf, fx.ConfirmationRecordHash)
	}
	prevHead := rows[len(rows)-1].Str("record_hash")

	// Extend the chain in Go and re-verify the whole thing.
	rec := AppendAudit(db, strPtr(fx.ConfirmationID), strPtr(fx.UserID), "confirmed", O(F("decidedBy", fx.UserID)))
	if rec == "" {
		t.Fatal("append returned empty hash")
	}
	if !VerifyAuditChain(db) {
		t.Fatal("audit chain did not verify after a Go extension")
	}
	last := db.GetRow("SELECT * FROM audit_log ORDER BY rowid DESC LIMIT 1")
	if last.Str("prev_hash") != prevHead {
		t.Fatalf("new row did not chain from Node's head: %s != %s", last.Str("prev_hash"), prevHead)
	}
	// Payload round-trip: numbers survive re-serialization (JS 1 vs Go 1).
	if err := appendPayloadProbe(db); err != nil {
		t.Fatal(err)
	}
	if !VerifyAuditChain(db) {
		t.Fatal("audit chain broke on numeric payload round-trip")
	}
}

func appendPayloadProbe(db *DB) error {
	AppendAudit(db, nil, nil, "probe_payload", O(
		F("amountUsd", 10.0),
		F("ratio", 0.04),
		F("nested", O(F("atomic", "1300000"), F("ok", true), F("none", nil))),
		F("list", []any{"a", 1.0, false}),
		F("unicode", "S&P 500 — ñandú"),
	))
	return nil
}

func TestArgon2NodeHashVerifiesInGo(t *testing.T) {
	fx := loadFixtures(t)
	if fx.PasswordHash == "" || fx.PasswordPlain == "" {
		t.Fatal("fixture has no password hash")
	}
	if !VerifyPassword(fx.PasswordHash, fx.PasswordPlain) {
		t.Fatal("argon2 hash written by Node (npm argon2) failed to verify in Go")
	}
	if VerifyPassword(fx.PasswordHash, "wrong password") {
		t.Fatal("wrong password verified")
	}
	// Round-trip: a Go-issued hash verifies in Go too (same PHC parameters).
	hash, err := HashPassword("correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyPassword(hash, "correct horse battery staple") {
		t.Fatal("Go-issued hash does not verify")
	}
	if !hasPHCPrefix(hash) {
		t.Fatalf("hash %q is not argon2id PHC with npm-compatible params", hash)
	}
}

func hasPHCPrefix(s string) bool {
	return strings.HasPrefix(s, "$argon2id$v=19$m=65536,t=3,p=4$")
}

func TestSeedLoginThroughHTTP(t *testing.T) {
	fx := loadFixtures(t)
	path := copySeed(t)
	cfg := DefaultConfig()
	cfg.MCPEnabled = true
	cfg.RPCURL = "https://rpc.onda.test"
	cfg.RPCFallback = "https://rpc.onda.test"
	ResetUpstreamCaches()
	fxUp := NewFixtureUpstream()
	app, err := New(cfg, testDBTargetFromSeed(t, path), &fxUp.Upstream)
	if err != nil {
		t.Fatalf("open app on Node seed: %v", err)
	}
	defer app.Close()
	srv := newTestServer(t, app)

	// A user whose password_hash was produced by Node (npm argon2 inside
	// make-seed) logs in through Go: this is the production-hash path.
	if _, err := app.db.Exec("INSERT INTO users(id,email,password_hash,created_at) VALUES(?,?,?,?)", "u-node-hash", "node-hash@test.dev", fx.PasswordHash, NowIso()); err != nil {
		t.Fatal(err)
	}
	status, body := doJSON(t, srv, "POST", "/api/v1/auth/login", fmt.Sprintf(`{"email":"node-hash@test.dev","password":%q}`, fx.PasswordPlain), nil)
	if status != 200 {
		t.Fatalf("login with Node hash: status %d body %s", status, body)
	}
	// The seeded account (password123) owns the confirmation written by Node.
	status, body = doJSON(t, srv, "POST", "/api/v1/auth/login", `{"email":"seed@test.dev","password":"password123"}`, nil)
	if status != 200 {
		t.Fatalf("login seeded account: %d %s", status, body)
	}
	csrf := strField(mustParse(t, body), "csrfToken")
	session := sessionFromSrv(t, app, body)

	// The seeded confirmation is visible with Node's stored values.
	status, body = doJSON(t, srv, "GET", "/api/v1/confirmations/"+fx.ConfirmationID, "", map[string]string{
		"cookie":       SESSION_COOKIE + "=" + session,
		"x-csrf-token": csrf,
	})
	if status != 200 {
		t.Fatalf("get seeded confirmation: %d %s", status, body)
	}
	parsed := mustParse(t, body)
	if v, _ := ObjGet(parsed, "quotedOut").(string); v != "0.013" {
		t.Fatalf("quotedOut = %q, want 0.013 (Node's serialization)", v)
	}
}

func sessionFromSrv(t *testing.T, app *App, loginBody string) string {
	t.Helper()
	userID := strField(mustParse(t, loginBody), "id")
	s := app.db.GetRow("SELECT id FROM sessions WHERE user_id=? ORDER BY created_at DESC LIMIT 1", userID)
	if s == nil {
		t.Fatalf("no session row after login (%s)", loginBody)
	}
	return s.Str("id")
}
