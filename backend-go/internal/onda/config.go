package onda

import (
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// Environment names accepted by ONDA_ENV. Production is the default so an
// unset variable never relaxes a guard.
const (
	envProduction = "production"
	envStaging    = "staging"
)

// defaultSessionSecret is the development placeholder. A staging process must
// never sign sessions with it, so Validate rejects it there.
const defaultSessionSecret = "dev-only-change-me-at-least-32-chars!!"

type Config struct {
	Port int
	// Env is ONDA_ENV: "production" when unset, "staging" in the devnet
	// rehearsal environment. Staging is the only value that adds guards.
	Env string
	// StagingDBHosts is the allowlist of database hosts a staging process may
	// use, from ONDA_STAGING_DB_HOSTS (comma separated). Validate requires a
	// non-empty list in staging, so the production database host is rejected
	// unless someone explicitly adds it.
	StagingDBHosts []string
	SessionSecret  string
	DatabasePath   string
	// Backend is DialectSQLite (default) or DialectPostgres. PostgreSQL also
	// needs DatabaseURL; SQLite keeps using DatabasePath.
	Backend              string
	DatabaseURL          string
	PGAutoMigrate        bool
	PGMaxOpenConns       int
	PGMaxIdleConns       int
	PGConnMaxLifetimeMs  int64
	RPCURL               string
	RPCFallback          string
	WalletDevnetRPCURL   string
	AgentWallet          string
	SimulationProofTaker string
	ExecutionEnabled     bool
	ExecutionMode        string
	// ExecutionNetwork is the Solana cluster the signed-execution path reads
	// and submits to. devnet is the rehearsal network: Jupiter only serves
	// mainnet, so a devnet run is exercised through cmd/devnet-rehearsal.
	ExecutionNetwork     string
	ExecutionPerProposal float64
	ExecutionDailyCap    float64
	// ExecutionWaitMs bounds how long POST /submit waits for finality before
	// answering "processing"; the reconciler finishes it by signature.
	ExecutionWaitMs      int64
	AgentMode            string
	GateTTLMs            int64
	SlippageBps          int64
	PaperFaucetCapUSD    float64
	PaperPerProposalUSD  float64
	PaperDailyCapUSD     float64
	PaperPlanEnabled     bool
	MCPEnabled           bool
	MCPOAuthEnabled      bool
	MCPOAuthRegisterHour int
	MCPOAuthAccessTTLSec int64
	PublicBaseURL        string
	MCPContractVersion   string
	SQLiteBusyTimeoutMs  int64
	SQLiteBootBudgetMs   int64
	SQLiteJournalMode    string
	MCPTokenTTLDays      int
	TrustProxy           bool
	DemoModeEnabled      bool
	DemoTTLHours         float64
	DemoFundsUSD         float64
	DemoPerIPPerHour     int
	DemoMaxActive        int
	DemoMaxTokens        int
	SSEPriceTickMs       int64
	SSEHeartbeatMs       int64
	ServerVersion        string
}

func envOr(k, def string) string {
	if v, ok := os.LookupEnv(k); ok {
		return v
	}
	return def
}

func numEnv(k string, def float64) float64 {
	v, ok := os.LookupEnv(k)
	if !ok || v == "" {
		return def
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil || f != f {
		return 0 // JS Number("abc") is NaN
	}
	return f
}

func defaultJournalMode() string {
	raw := envOr("SQLITE_JOURNAL_MODE", "DELETE")
	v := strings.ToUpper(strings.TrimSpace(raw))
	switch v {
	case "WAL", "DELETE", "TRUNCATE", "PERSIST", "MEMORY", "OFF":
		return v
	}
	fmt.Fprintf(os.Stderr, "[db] WARNING: invalid SQLITE_JOURNAL_MODE=%q; falling back to DELETE (applies only when creating a new database)\n", raw)
	return "DELETE"
}

// NormalizeBackend accepts the two engines this build supports and reports an
// error for anything else, so a typo never silently falls back to SQLite.
func NormalizeBackend(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "sqlite", "sqlite3":
		return DialectSQLite, nil
	case "postgres", "postgresql", "pg":
		return DialectPostgres, nil
	}
	return "", fmt.Errorf("unsupported ONDA_DB_BACKEND=%q: use sqlite or postgres", raw)
}

// normalizeEnv maps ONDA_ENV onto the two supported names. An unknown value is
// returned unchanged so Validate rejects it instead of silently treating a typo
// as production.
func normalizeEnv(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

func splitList(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if v := strings.ToLower(strings.TrimSpace(part)); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// Validate enforces the staging invariants at boot. A staging process that could
// reach mainnet, enable execution, sign sessions with the repository placeholder
// or open the production database never starts: the alternative is a rehearsal
// environment that silently spends real money.
func (c *Config) Validate() error {
	switch c.Env {
	case envProduction:
		return nil
	case envStaging:
	default:
		return fmt.Errorf("unsupported ONDA_ENV=%q: use %s or %s", c.Env, envProduction, envStaging)
	}
	if c.ExecutionEnabled {
		return fmt.Errorf("ONDA_ENV=staging forbids EXECUTION_ENABLED=true")
	}
	if c.ExecutionNetwork != networkDevnet {
		return fmt.Errorf("ONDA_ENV=staging requires EXECUTION_NETWORK=%s (got %q)", networkDevnet, c.ExecutionNetwork)
	}
	if c.SessionSecret == defaultSessionSecret || len(c.SessionSecret) < 32 {
		return fmt.Errorf("ONDA_ENV=staging requires a SESSION_SECRET of at least 32 bytes that is not the development placeholder")
	}
	if c.Backend != DialectPostgres {
		return fmt.Errorf("ONDA_ENV=staging requires ONDA_DB_BACKEND=postgres")
	}
	host, err := databaseHost(c.DatabaseURL)
	if err != nil {
		return fmt.Errorf("ONDA_ENV=staging: %v", err)
	}
	if len(c.StagingDBHosts) == 0 {
		return fmt.Errorf("ONDA_ENV=staging requires ONDA_STAGING_DB_HOSTS (the staging database host allowlist)")
	}
	allowed := false
	for _, h := range c.StagingDBHosts {
		if h == host {
			allowed = true
			break
		}
	}
	if !allowed {
		return fmt.Errorf("ONDA_ENV=staging refuses DATABASE_URL host %q: not in ONDA_STAGING_DB_HOSTS", host)
	}
	if strings.Contains(strings.ToLower(c.RPCURL), "mainnet") {
		return fmt.Errorf("ONDA_ENV=staging refuses a mainnet SOLANA_RPC_URL")
	}
	if !strings.Contains(strings.ToLower(c.WalletDevnetRPCURL), "devnet") {
		return fmt.Errorf("ONDA_ENV=staging requires WALLET_DEVNET_RPC_URL to point at devnet (got %q)", c.WalletDevnetRPCURL)
	}
	return nil
}

func databaseHost(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("DATABASE_URL is empty")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("DATABASE_URL is not a URL: %v", err)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", fmt.Errorf("DATABASE_URL has no host")
	}
	return host, nil
}

func DefaultConfig() *Config {
	backend, err := NormalizeBackend(envOr("ONDA_DB_BACKEND", ""))
	if err != nil {
		fmt.Fprintf(os.Stderr, "[db] WARNING: %v; keeping SQLite\n", err)
		backend = DialectSQLite
	}
	return &Config{
		Port:                 int(numEnv("PORT", 3001)),
		Env:                  normalizeEnv(envOr("ONDA_ENV", envProduction)),
		StagingDBHosts:       splitList(envOr("ONDA_STAGING_DB_HOSTS", "")),
		SessionSecret:        envOr("SESSION_SECRET", defaultSessionSecret),
		DatabasePath:         envOr("DATABASE_PATH", "./data/app.sqlite"),
		Backend:              backend,
		DatabaseURL:          envOr("DATABASE_URL", ""),
		PGAutoMigrate:        os.Getenv("ONDA_DB_AUTO_MIGRATE") == "true",
		PGMaxOpenConns:       int(numEnv("ONDA_PG_MAX_OPEN_CONNS", 10)),
		PGMaxIdleConns:       int(numEnv("ONDA_PG_MAX_IDLE_CONNS", 10)),
		PGConnMaxLifetimeMs:  int64(numEnv("ONDA_PG_CONN_MAX_LIFETIME_MS", 0)),
		RPCURL:               envOr("SOLANA_RPC_URL", "https://api.mainnet-beta.solana.com"),
		RPCFallback:          envOr("SOLANA_RPC_FALLBACK_URL", "https://solana-rpc.publicnode.com"),
		WalletDevnetRPCURL:   envOr("WALLET_DEVNET_RPC_URL", "https://api.devnet.solana.com"),
		AgentWallet:          envOr("AGENT_WALLET_ADDRESS", "DbjQkyag5Fnb8tbWe2BFWFAXmYrn6qAWDqk5Uqv2pCcu"),
		SimulationProofTaker: envOr("SIMULATION_PROOF_TAKER", "2AQdpHJ2JpcEgPiATUXjQxA8QmafFegfQwSLWSprPicm"),
		ExecutionEnabled:     os.Getenv("EXECUTION_ENABLED") == "true",
		ExecutionMode:        envOr("EXECUTION_MODE", "paper"),
		ExecutionNetwork:     envOr("EXECUTION_NETWORK", networkMainnet),
		ExecutionPerProposal: numEnv("EXECUTION_PER_PROPOSAL_CAP_USD", 25),
		ExecutionDailyCap:    numEnv("EXECUTION_DAILY_CAP_USD", 50),
		ExecutionWaitMs:      int64(numEnv("EXECUTION_WAIT_MS", 15000)),
		AgentMode:            envOr("AGENT_MODE", "parser"),
		GateTTLMs:            int64(numEnv("GATE_TTL_MS", 60000)),
		SlippageBps:          int64(numEnv("SLIPPAGE_BPS", 50)),
		PaperFaucetCapUSD:    numEnv("PAPER_FAUCET_CAP_USD", 1000),
		PaperPerProposalUSD:  numEnv("PAPER_PER_PROPOSAL_CAP_USD", 25),
		PaperDailyCapUSD:     numEnv("PAPER_DAILY_CAP_USD", 50),
		PaperPlanEnabled:     os.Getenv("PAPER_PLAN_ENABLED") == "true",
		MCPEnabled:           os.Getenv("MCP_ENABLED") == "true",
		MCPOAuthEnabled:      os.Getenv("MCP_OAUTH_ENABLED") == "true",
		MCPOAuthRegisterHour: int(numEnv("MCP_OAUTH_REGISTER_PER_HOUR", 10)),
		MCPOAuthAccessTTLSec: int64(numEnv("MCP_OAUTH_ACCESS_TTL_SEC", 3600)),
		PublicBaseURL:        strings.TrimSuffix(envOr("PUBLIC_BASE_URL", "http://localhost:5173"), "/"),
		MCPContractVersion:   "1.0.0",
		SQLiteBusyTimeoutMs:  int64(numEnv("SQLITE_BUSY_TIMEOUT_MS", 5000)),
		SQLiteBootBudgetMs:   int64(numEnv("SQLITE_BOOT_BUDGET_MS", 30000)),
		SQLiteJournalMode:    defaultJournalMode(),
		MCPTokenTTLDays:      90,
		TrustProxy:           os.Getenv("TRUST_PROXY") == "true",
		DemoModeEnabled:      os.Getenv("DEMO_MODE_ENABLED") == "true",
		DemoTTLHours:         numEnv("DEMO_TTL_HOURS", 24),
		DemoFundsUSD:         1000,
		DemoPerIPPerHour:     int(numEnv("DEMO_PER_IP_PER_HOUR", 3)),
		DemoMaxActive:        int(numEnv("DEMO_MAX_ACTIVE", 200)),
		DemoMaxTokens:        1,
		SSEPriceTickMs:       int64(numEnv("SSE_PRICE_TICK_MS", 12000)),
		SSEHeartbeatMs:       int64(numEnv("SSE_HEARTBEAT_MS", 20000)),
		ServerVersion:        "0.10.1",
	}
}
