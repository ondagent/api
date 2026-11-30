// Command devnet-rehearsal exercises the server side of Onda's signed-execution
// path against Solana devnet: build a 0.001 SOL transfer, sign it with a local
// test key (a stand-in for the user's Phantom prompt), submit it through the
// same client production uses, wait for finality and reconcile the balances.
//
// It never touches the Onda database, the paper ledger, Jupiter or xStocks, and
// it refuses anything but devnet:
//
//	EXECUTION_NETWORK=devnet DEVNET_KEYPAIR_PATH=~/.onda/devnet-test-key.json \
//	  go run ./cmd/devnet-rehearsal
//
// A receipt is printed only for a finalized transaction whose deltas match. If
// finality is not observed, the printed signature must be looked up, never
// resent.
package main

import (
	"fmt"
	"os"
	"path/filepath"

	"onda/backend-go/internal/onda"
)

func main() {
	keyPath := os.Getenv(onda.RehearsalKeyEnv)
	if keyPath == "" {
		fmt.Fprintf(os.Stderr, "Falta %s: apuntá a una clave de prueba devnet 0600 fuera del repo.\n", onda.RehearsalKeyEnv)
		os.Exit(2)
	}
	key, err := onda.LoadRehearsalKey(expandHome(keyPath))
	if err != nil {
		fmt.Fprintf(os.Stderr, "Ensayo devnet detenido: %v\n", err)
		os.Exit(1)
	}
	cfg := onda.DefaultConfig()
	if cfg.ExecutionNetwork != "devnet" {
		cfg.ExecutionNetwork = "devnet"
	}
	chain := onda.NewChain(cfg, nil)
	publish := func(event string, payload onda.JObj) {
		fmt.Println(string(onda.MarshalJS(append(onda.O(onda.F("event", event), onda.F("mode", "live-devnet")), payload...))))
	}
	if _, err := onda.RunDevnetRehearsal(chain, key, onda.RehearsalLamports, publish); err != nil {
		fmt.Fprintf(os.Stderr, "Ensayo devnet detenido: %v\n", err)
		os.Exit(1)
	}
}

func expandHome(path string) string {
	if len(path) > 1 && path[0] == '~' {
		home, err := os.UserHomeDir()
		if err == nil {
			return filepath.Join(home, path[1:])
		}
	}
	return path
}
