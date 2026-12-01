package onda

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Small HTTP helpers shared by the parity tests. Everything runs against a
// real httptest server with the offline fixture upstream.

func newTestServer(t *testing.T, app *App) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(app.Handler())
	t.Cleanup(srv.Close)
	return srv
}

func doJSON(t *testing.T, srv *httptest.Server, method, path, body string, headers map[string]string) (int, string) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, srv.URL+path, reader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != "" {
		req.Header.Set("content-type", "application/json")
	}
	for k, v := range headers {
		if k == "cookie" {
			parts := strings.SplitN(v, "=", 2)
			req.AddCookie(&http.Cookie{Name: parts[0], Value: parts[1]})
			continue
		}
		req.Header.Set(k, v)
	}
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(data)
}

func mustParse(t *testing.T, body string) JObj {
	t.Helper()
	parsed, err := jsParse([]byte(body))
	if err != nil {
		t.Fatalf("parse body %q: %v", body, err)
	}
	obj, ok := parsed.(JObj)
	if !ok {
		t.Fatalf("body is not an object: %q", body)
	}
	return obj
}

func errCode(body string) string {
	parsed, err := jsParse([]byte(body))
	if err != nil {
		return ""
	}
	obj, ok := parsed.(JObj)
	if !ok {
		return ""
	}
	e, ok := ObjGet(obj, "error").(JObj)
	if !ok {
		return ""
	}
	s, _ := ObjGet(e, "code").(string)
	return s
}

// authedUser registers, logs in, creates a paper wallet and funds it, mirroring
// the Node test helper.
type authedUser struct {
	id, email, session, csrf, walletID string
}

func mkUser(t *testing.T, srv *httptest.Server, email string) *authedUser {
	t.Helper()
	if st, body := doJSON(t, srv, "POST", "/api/v1/auth/register", fmt.Sprintf(`{"email":%q,"password":"password123"}`, email), nil); st != 201 {
		t.Fatalf("register %s: %d %s", email, st, body)
	}
	// One login request yields both the CSRF token (body) and the session
	// cookie, so the pair always belongs to the same session.
	req, _ := http.NewRequest("POST", srv.URL+"/api/v1/auth/login", strings.NewReader(fmt.Sprintf(`{"email":%q,"password":"password123"}`, email)))
	req.Header.Set("content-type", "application/json")
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("login %s: %v", email, err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 {
		t.Fatalf("login %s: %d %s", email, res.StatusCode, data)
	}
	session := ""
	for _, c := range res.Cookies() {
		if c.Name == SESSION_COOKIE {
			session = c.Value
		}
	}
	if session == "" {
		t.Fatalf("login %s set no session cookie", email)
	}
	login := mustParse(t, string(data))
	u := &authedUser{
		id:      strField(login, "id"),
		email:   email,
		session: session,
		csrf:    strField(login, "csrfToken"),
	}
	st, body := doJSON(t, srv, "POST", "/api/v1/wallets", "", u.headers())
	if st != 201 {
		t.Fatalf("create wallet: %d %s", st, body)
	}
	u.walletID = strField(mustParse(t, body), "id")
	if st, body := doJSON(t, srv, "POST", "/api/v1/wallets/"+u.walletID+"/deposit", `{"amountUsd":100}`, u.headers()); st != 200 {
		t.Fatalf("deposit: %d %s", st, body)
	}
	return u
}

func (u *authedUser) headers() map[string]string {
	return map[string]string{"cookie": SESSION_COOKIE + "=" + u.session, "x-csrf-token": u.csrf}
}

func TestConfigJournalModeAndEnv(t *testing.T) {
	t.Setenv("SQLITE_JOURNAL_MODE", "wal")
	if got := DefaultConfig().SQLiteJournalMode; got != "WAL" {
		t.Fatalf("journal mode = %q, want WAL (case-insensitive)", got)
	}
	t.Setenv("SQLITE_JOURNAL_MODE", "nonsense")
	if got := DefaultConfig().SQLiteJournalMode; got != "DELETE" {
		t.Fatalf("invalid journal mode fell back to %q, want DELETE", got)
	}
	if got := NormalizeJournalMode("", "DELETE"); got != "DELETE" {
		t.Fatalf("empty mode = %q", got)
	}
	if got := DefaultConfig().ServerVersion; got != "0.10.1" {
		t.Fatalf("serverVersion = %q, want 0.10.1 until full parity ships", got)
	}
}

func TestOpenDbExistingKeepsJournalMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "wal.sqlite")
	cfg := DefaultConfig()
	cfg.SQLiteJournalMode = "WAL"
	db, err := OpenDb(path, cfg)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	var mode string
	_ = db.QueryRow("PRAGMA journal_mode").Scan(&mode)
	AppendAudit(db, nil, nil, "probe", O())
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if strings.ToLower(mode) != "wal" {
		t.Fatalf("new db mode = %q, want wal", mode)
	}
	// Reopening an existing WAL database must NOT force a switch, even when the
	// configured mode says DELETE (this is the production-DB case, DIN-30).
	cfg2 := DefaultConfig()
	cfg2.SQLiteJournalMode = "DELETE"
	db2, err := OpenDb(path, cfg2)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db2.Close()
	var mode2 string
	if err := db2.QueryRow("PRAGMA journal_mode").Scan(&mode2); err != nil {
		t.Fatalf("read mode: %v", err)
	}
	if strings.ToLower(mode2) != "wal" {
		t.Fatalf("existing db mode switched to %q; it must be respected", mode2)
	}
	if !VerifyAuditChain(db2) {
		t.Fatal("audit chain lost across WAL reopen")
	}
}

func TestOpenDbZeroByteFileRecreated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty.sqlite")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	db, err := OpenDb(path, DefaultConfig())
	if err != nil {
		t.Fatalf("open 0-byte db: %v", err)
	}
	defer db.Close()
	if r := db.GetRow("SELECT COUNT(*) n FROM users"); r == nil {
		t.Fatal("schema missing after 0-byte recovery")
	}
}

func TestOpenDbCorruptFileIsNeverDeleted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "corrupt.sqlite")
	payload := []byte(strings.Repeat("not a sqlite database at all", 40))
	if err := os.WriteFile(path, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := OpenDb(path, DefaultConfig())
	if err == nil {
		t.Fatal("opening a corrupt db succeeded")
	}
	if _, ok := err.(*DbCorruptError); !ok {
		t.Fatalf("error = %T %v, want DbCorruptError", err, err)
	}
	after, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatalf("corrupt file was removed: %v", readErr)
	}
	if len(after) != len(payload) {
		t.Fatalf("corrupt file was modified: %d bytes, want %d", len(after), len(payload))
	}
}

func TestOpenDbBusyBudgetExpires(t *testing.T) {
	path := filepath.Join(t.TempDir(), "busy.sqlite")
	cfg := DefaultConfig()
	cfg.SQLiteJournalMode = "DELETE"
	holder, err := OpenDb(path, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if _, err := holder.Exec("PRAGMA journal_mode=DELETE"); err != nil {
		t.Fatalf("set delete mode: %v", err)
	}
	// Force the boot to need a write lock: the fast path only skips writes when
	// every required object already exists.
	if _, err := holder.Exec("DROP TABLE demo_users"); err != nil {
		t.Fatalf("drop demo_users: %v", err)
	}
	tx, err := holder.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("INSERT INTO users(id,email,password_hash,created_at) VALUES('x','x@x','h','t')"); err != nil {
		t.Fatal(err)
	}
	// A second open with a tiny busy_timeout and budget must fail fast with the
	// typed DB_BUSY error instead of hanging.
	cfg2 := DefaultConfig()
	cfg2.SQLiteBusyTimeoutMs = 100
	cfg2.SQLiteBootBudgetMs = 300
	start := time.Now()
	_, err = OpenDb(path, cfg2)
	if err == nil {
		_ = tx.Rollback()
		t.Fatal("open succeeded while another connection held the write lock")
	}
	if _, ok := err.(*DbBusyError); !ok {
		t.Fatalf("error = %T %v, want DbBusyError", err, err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("busy retry budget overran: %v", elapsed)
	}
	_ = tx.Rollback()
	// Once the lock is released the same config opens fine.
	db, err := OpenDb(path, cfg2)
	if err != nil {
		t.Fatalf("open after release: %v", err)
	}
	db.Close()
}

func TestJSNumberAndFmtParity(t *testing.T) {
	cases := map[float64]string{
		0:                  "0",
		1:                  "1",
		-1:                 "-1",
		0.1:                "0.1",
		1e21:               "1e+21",
		1e-7:               "1e-7",
		123456789012345680: "123456789012345680",
		1.5:                "1.5",
		100:                "100",
	}
	for in, want := range cases {
		if got := JSNumber(in); got != want {
			t.Errorf("JSNumber(%v) = %q, want %q", in, got, want)
		}
	}
	// fmtAtomic / toLocaleString("es-AR", {maximumFractionDigits: 6})
	fmtCases := []struct {
		atomic   string
		decimals int
		want     string
	}{
		{"1300000", 8, "0,013"},
		{"9866666", 8, "0,098667"}, // 8 decimals rounded to Intl max 6
		{"100000000", 6, "100"},
		{"1004500000", 6, "1.004,5"},
		{"1234567", 6, "1,234567"},
	}
	for _, c := range fmtCases {
		if got := FmtAtomic(c.atomic, c.decimals); got != c.want {
			t.Errorf("FmtAtomic(%s,%d) = %q, want %q", c.atomic, c.decimals, got, c.want)
		}
	}
	if got := ToAtomicUsd(10); got != "10000000" {
		t.Errorf("ToAtomicUsd(10) = %q", got)
	}
}

func TestJSONRoundTripMarshalsLikeJS(t *testing.T) {
	body := `{"a":1,"b":0.04,"c":"ñ—","d":null,"e":true,"f":[1,"x"],"g":{"h":1e21}}`
	parsed, err := jsParse([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(MarshalJS(parsed)); got != `{"a":1,"b":0.04,"c":"ñ—","d":null,"e":true,"f":[1,"x"],"g":{"h":1e+21}}` {
		t.Fatalf("round-trip = %s", got)
	}
	// Invalid JSON is an error (the Node parser throws, surfacing a 500).
	if _, err := jsParse([]byte("{oops")); err == nil {
		t.Fatal("invalid JSON parsed without error")
	}
	_ = json.Valid
}
