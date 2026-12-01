package onda

import (
	"strings"
)

// demo.ts port: ephemeral one-click demo sessions (DIN-44).

const DemoEmailDomain = "demo.onda.invalid"

func IsDemoEmail(email string) bool {
	return strings.HasSuffix(strings.ToLower(email), "@"+DemoEmailDomain)
}

func (a *App) DemoExpiry(userID string) (string, bool) {
	r := a.db.GetRow("SELECT expires_at FROM demo_users WHERE user_id=?", userID)
	if r == nil {
		return "", false
	}
	return r.Str("expires_at"), true
}

func (a *App) activeDemoCount() int {
	r := a.db.GetRow("SELECT COUNT(*) n FROM demo_users WHERE expires_at>?", NowIso())
	if r == nil {
		return 0
	}
	return int(r.Int("n"))
}

type DemoUser struct {
	UserID  string
	Email   string
	Expires string
}

func (a *App) CreateDemoUser() (*DemoUser, error) {
	if a.activeDemoCount() >= a.cfg.DemoMaxActive {
		return nil, makeErr("DEMO_CAPACITY", "La demo está llena ahora mismo. Probá de nuevo en un rato.", 503)
	}
	userID := ID()
	walletID := ID()
	now := NowIso()
	expires := isoMs(NowMs() + int64(a.cfg.DemoTTLHours*3600000))
	email := "demo-" + hexSecret(6) + "@" + DemoEmailDomain
	_, err := a.db.Exec("INSERT INTO users(id,email,password_hash,created_at) VALUES(?,?,?,?)", userID, email, "!demo-no-password", now)
	if err != nil {
		return nil, err
	}
	_, _ = a.db.Exec("INSERT INTO demo_users VALUES(?,?,?)", userID, expires, now)
	_, _ = a.db.Exec("INSERT INTO wallets(id,user_id,provider,mode,solana_address,created_at) VALUES(?,?,?,?,?,?)", walletID, userID, "paper-ledger", "paper", nil, now)
	_, _ = a.db.Exec("INSERT INTO paper_ledger VALUES(?,?,?,?,?,?,?,?,?,?,?)",
		ID(), userID, walletID, "paper_faucet", "USDC", USDC.Mint, ToAtomicUsd(a.cfg.DemoFundsUSD), a.cfg.DemoFundsUSD, nil, "paper_faucet", now)
	AppendAudit(a.db, nil, &userID, "demo_session_created", O(
		F("expiresAt", expires), F("fundsUsd", a.cfg.DemoFundsUSD),
	))
	return &DemoUser{UserID: userID, Email: email, Expires: expires}, nil
}

func (a *App) CleanupExpiredDemo(now string) int {
	if now == "" {
		now = NowIso()
	}
	rows := a.db.AllRows("SELECT user_id FROM demo_users WHERE expires_at<=?", now)
	for _, r := range rows {
		u := r.Str("user_id")
		tx, err := a.db.Begin()
		if err != nil {
			continue
		}
		exec := func(q string, args ...any) {
			_, _ = tx.Exec(q, args...)
		}
		exec("DELETE FROM executions WHERE order_id IN (SELECT o.id FROM orders o JOIN confirmations c ON c.id=o.confirmation_id WHERE c.user_id=?)", u)
		exec("DELETE FROM orders WHERE confirmation_id IN (SELECT id FROM confirmations WHERE user_id=?)", u)
		exec("DELETE FROM oauth_tokens WHERE grant_id IN (SELECT id FROM oauth_grants WHERE user_id=?)", u)
		for _, t := range []string{"confirmations", "quotes", "paper_ledger", "wallets", "sessions", "mcp_tokens", "oauth_grants", "oauth_codes"} {
			exec("DELETE FROM "+t+" WHERE user_id=?", u)
		}
		exec("DELETE FROM users WHERE id=?", u)
		exec("DELETE FROM demo_users WHERE user_id=?", u)
		if err := tx.Commit(); err != nil {
			_ = tx.Rollback()
			continue
		}
		AppendAudit(a.db, nil, &u, "demo_session_expired", O())
	}
	return len(rows)
}
