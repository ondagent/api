package main

import (
	"fmt"
	"log"
	"os"

	"onda/backend-go/internal/onda"
)

func main() {
	cfg := onda.DefaultConfig()
	if err := cfg.Validate(); err != nil {
		log.Fatalf("config rejected: %v", err)
	}
	// `onda-api migrate` applies the versioned schema migrations and exits.
	// Serving never migrates: two replicas would race, so a boot that finds an
	// unexpected schema version fails closed and says to run this.
	if len(os.Args) > 1 && os.Args[1] == "migrate" {
		if cfg.Backend != onda.DialectPostgres {
			log.Fatalf("migrate applies to the postgres backend: set ONDA_DB_BACKEND=postgres and DATABASE_URL")
		}
		db, err := onda.OpenPgMigratable(cfg.DatabaseURL, cfg)
		if err != nil {
			log.Fatalf("%v", err)
		}
		defer db.Close()
		applied, err := onda.ApplyPostgresMigrations(db)
		if err != nil {
			log.Fatalf("migrate: %v", err)
		}
		version, checksum, _ := onda.PostgresSchemaState(db)
		if len(applied) == 0 {
			fmt.Printf("schema already at %s (%s)\n", version, checksum)
		} else {
			fmt.Printf("applied %v; schema now at %s\n", applied, version)
		}
		return
	}
	dbPath := cfg.DatabasePath
	app, err := onda.New(cfg, dbPath, nil)
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	defer app.Close()
	if err := app.BootCheck(); err != nil {
		log.Fatalf("%v", err)
	}
	if app.SimulatedUpstream() {
		fmt.Println("Modo simulado: quotes, órdenes y precios desde fixtures locales; no se consulta Jupiter ni el RPC")
	} else {
		fmt.Println("Registry boot check OK (Jupiter verified, fail-closed)")
	}
	addr := fmt.Sprintf(":%d", cfg.Port)
	fmt.Printf("API v%s en %s mode=%s executionEnabled=%v agentMode=%s mcpEnabled=%v\n",
		cfg.ServerVersion, addr, cfg.ExecutionMode, cfg.ExecutionEnabled, cfg.AgentMode, cfg.MCPEnabled)
	srv := newServer(addr, app)
	if err := srv.ListenAndServe(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
