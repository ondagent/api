// parity-mkdb writes a database using only the Go implementation, so the Node
// implementation can be asked to verify the persisted formats it produced:
// the audit chain (sha256 over ordered JSON) and the confirmations chain.
// No network: it creates a paper wallet, a quote row and a confirmation.
//
//	go run ./cmd/parity-mkdb /tmp/go.sqlite
package main

import (
	"fmt"
	"log"
	"os"

	"onda/backend-go/internal/onda"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: parity-mkdb <db-path>")
		os.Exit(2)
	}
	path := os.Args[1]
	_ = os.Remove(path)
	cfg := onda.DefaultConfig()
	app, err := onda.New(cfg, path, nil)
	if err != nil {
		log.Fatalf("open: %v", err)
	}
	defer app.Close()
	db := app.DB()

	userID, walletID, quoteID := onda.ID(), onda.ID(), onda.ID()
	now := onda.NowIso()
	must(db.RunE("INSERT INTO users VALUES(?,?,?,?)", userID, "go-writer@test.dev", "!not-a-real-hash", now))
	must(db.RunE("INSERT INTO wallets VALUES(?,?,?,?,?,?)", walletID, userID, "paper-ledger", "paper", nil, now))
	must(db.RunE("INSERT INTO paper_ledger VALUES(?,?,?,?,?,?,?,?,?,?,?)", onda.ID(), userID, walletID, "paper_faucet", "USDC", onda.USDC.Mint, "100000000", 100.0, nil, "paper_faucet", now))
	must(db.RunE("INSERT INTO quotes VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)", quoteID, userID, walletID, onda.USDC.Mint, onda.Registry[0].Mint, "10000000", "1300000", "1280500", int64(50), 0.04, "go-req", "dHg=", onda.ISOIn(30000), nil, now))

	conf, err := app.CreateConfirmation(userID, walletID, quoteID, "Invertí 10 USD en el S&P 500", "SPYx", "buy", nil)
	if err != nil {
		log.Fatalf("confirmation: %v", err)
	}
	confID := conf.Str("id")
	ctx := &reqCtxStub{user: userID, conf: confID}
	ctx.present(db)
	if _, err := app.ExecuteConfirmation(confID); err != nil {
		log.Fatalf("execute: %v", err)
	}
	fmt.Printf("wrote %s with user=%s confirmation=%s\n", path, userID, confID)
}

type reqCtxStub struct{ user, conf string }

func (s *reqCtxStub) present(db *onda.DB) {
	db.Run("UPDATE confirmations SET status='pending_confirmation', presented_at=? WHERE id=?", onda.NowIso(), s.conf)
	onda.AppendAudit(db, &s.conf, &s.user, "presented", onda.O())
	db.Run("UPDATE confirmations SET status='confirmed', decided_at=? WHERE id=?", onda.NowIso(), s.conf)
	onda.AppendAudit(db, &s.conf, &s.user, "confirmed", onda.O(onda.F("decidedBy", s.user)))
}

func must(_ int64, err error) {
	if err != nil {
		log.Fatal(err)
	}
}
