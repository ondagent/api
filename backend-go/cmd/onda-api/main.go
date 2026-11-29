// Onda API in Go: same external behavior as the Fastify implementation in
// apps/api (which stays runnable). See backend-go/README.md and
// MIGRATION-REPORT.md. Execution stays paper-only and fail-closed.
package main

import (
	"fmt"
	"log"
	"os"

	"onda/backend-go/internal/onda"
)

func main() {
	cfg := onda.DefaultConfig()
	dbPath := cfg.DatabasePath
	app, err := onda.New(cfg, dbPath, nil)
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	defer app.Close()
	if err := app.BootCheck(); err != nil {
		log.Fatalf("%v", err)
	}
	fmt.Println("Registry boot check OK (Jupiter verified, fail-closed)")
	addr := fmt.Sprintf(":%d", cfg.Port)
	fmt.Printf("API v%s en %s mode=%s executionEnabled=%v agentMode=%s mcpEnabled=%v\n",
		cfg.ServerVersion, addr, cfg.ExecutionMode, cfg.ExecutionEnabled, cfg.AgentMode, cfg.MCPEnabled)
	srv := newServer(addr, app)
	if err := srv.ListenAndServe(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
