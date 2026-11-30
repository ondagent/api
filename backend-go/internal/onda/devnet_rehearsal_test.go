package onda

import (
	"crypto/ed25519"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The devnet rehearsal is exercised offline against the fixture RPC: the wire
// format, the submit call and the reconciliation rules are the production ones,
// only the transport is fake. A real devnet run is a manual, funded step.

func TestDevnetRehearsalBuildsAndReconcilesOffline(t *testing.T) {
	_, priv := testKeypair(t)
	pub := priv.Public().(ed25519.PublicKey)
	cfg := DefaultConfig()
	cfg.ExecutionNetwork = networkDevnet
	fx := NewFixtureUpstream()
	fx.SolLamports = 1_000_000_000
	chain := NewChain(cfg, &fx.Upstream)

	var submitted string
	fx.TxFn = func(string) (JObj, bool) {
		return O(
			F("slot", float64(99)),
			F("meta", O(
				F("err", nil), F("fee", float64(5000)),
				F("preBalances", []any{float64(1_000_000_000), float64(0)}),
				F("postBalances", []any{float64(1_000_000_000 - RehearsalLamports - 5000), float64(RehearsalLamports)}),
			)),
		), true
	}
	prevSleep := chainSleep
	chainSleep = func(d time.Duration) {}
	defer func() { chainSleep = prevSleep }()

	events := []string{}
	result, err := RunDevnetRehearsal(chain, priv, RehearsalLamports, func(event string, payload JObj) {
		events = append(events, event)
		if event == "submission-intent" {
			submitted = strField(payload, "signature")
		}
	})
	if err != nil {
		t.Fatalf("rehearsal: %v", err)
	}
	if submitted == "" || result.Signature != submitted {
		t.Fatalf("signature %q vs submitted %q", result.Signature, submitted)
	}
	if result.RecipientDelta != RehearsalLamports || result.Finality != "finalized" {
		t.Fatalf("receipt %s", string(MarshalJS(result.JSON())))
	}
	if !strings.HasSuffix(result.ExplorerURL, "?cluster=devnet") {
		t.Fatalf("explorer url %q", result.ExplorerURL)
	}
	if result.Sender != base58Encode(pub) {
		t.Fatalf("sender %q", result.Sender)
	}
	want := []string{"genesis-checked", "balance-checked", "submission-intent", "submission-acknowledged", "transfer-finalized"}
	if strings.Join(events, ",") != strings.Join(want, ",") {
		t.Fatalf("events %v", events)
	}
}

func TestDevnetRehearsalRefusesAMismatchedDelta(t *testing.T) {
	_, priv := testKeypair(t)
	cfg := DefaultConfig()
	cfg.ExecutionNetwork = networkDevnet
	fx := NewFixtureUpstream()
	fx.SolLamports = 1_000_000_000
	chain := NewChain(cfg, &fx.Upstream)
	fx.TxFn = func(string) (JObj, bool) {
		return O(F("slot", float64(99)), F("meta", O(
			F("err", nil), F("fee", float64(5000)),
			F("preBalances", []any{float64(1_000_000_000), float64(0)}),
			F("postBalances", []any{float64(1_000_000_000 - 1 - 5000), float64(1)}),
		))), true
	}
	prevSleep := chainSleep
	chainSleep = func(d time.Duration) {}
	defer func() { chainSleep = prevSleep }()
	if _, err := RunDevnetRehearsal(chain, priv, RehearsalLamports, nil); err == nil {
		t.Fatal("a transfer that delivered less was reported as a success")
	}
}

func TestDevnetRehearsalOnlyRunsOnDevnet(t *testing.T) {
	_, priv := testKeypair(t)
	cfg := DefaultConfig() // mainnet
	fx := NewFixtureUpstream()
	chain := NewChain(cfg, &fx.Upstream)
	if _, err := RunDevnetRehearsal(chain, priv, RehearsalLamports, nil); err == nil ||
		!strings.Contains(err.Error(), "devnet") {
		t.Fatalf("mainnet rehearsal error %v", err)
	}
	// And it refuses to sign with an underfunded key.
	cfg.ExecutionNetwork = networkDevnet
	chain = NewChain(cfg, &fx.Upstream)
	fx.SolLamports = 10
	if _, err := RunDevnetRehearsal(chain, priv, RehearsalLamports, nil); err == nil ||
		!strings.Contains(err.Error(), "saldo insuficiente") {
		t.Fatalf("unfunded rehearsal error %v", err)
	}
}

func TestRehearsalKeyPermissions(t *testing.T) {
	_, priv := testKeypair(t)
	dir := t.TempDir()
	path := dir + "/key.json"
	raw := []byte("[")
	for i, b := range []byte(priv) {
		if i > 0 {
			raw = append(raw, ',')
		}
		raw = append(raw, []byte(strconv.Itoa(int(b)))...)
	}
	raw = append(raw, ']')
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRehearsalKey(path); err == nil {
		t.Fatal("a world-readable key was accepted")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	key, err := LoadRehearsalKey(path)
	if err != nil {
		t.Fatalf("0600 key rejected: %v", err)
	}
	if !bytesEqual(key, priv) {
		t.Fatal("the loaded key does not match")
	}
}
