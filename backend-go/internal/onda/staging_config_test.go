package onda

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

// stagingConfig is a valid staging baseline. Each test below changes exactly one
// field, so a failure names the invariant that broke.
func stagingConfig() *Config {
	cfg := &Config{
		Port:                 3001,
		Env:                  envStaging,
		StagingDBHosts:       []string{"pg-onda-stg.postgres.database.azure.com"},
		SessionSecret:        strings.Repeat("s", 48),
		Backend:              DialectPostgres,
		DatabaseURL:          "postgres://onda:pw@pg-onda-stg.postgres.database.azure.com:5432/onda_stg?sslmode=verify-full",
		ExecutionEnabled:     false,
		ExecutionNetwork:     networkDevnet,
		ExecutionMode:        "paper",
		AgentMode:            "parser",
		RPCURL:               "https://devnet.helius-rpc.com/?api-key=test",
		WalletDevnetRPCURL:   "https://api.devnet.solana.com",
		ServerVersion:        "0.10.1",
		MCPContractVersion:   "1.0.0",
		MCPEnabled:           true,
		SQLiteBusyTimeoutMs:  5000,
		SQLiteBootBudgetMs:   30000,
		MCPTokenTTLDays:      90,
		ExecutionPerProposal: 25,
		ExecutionDailyCap:    50,
	}
	return cfg
}

func TestStagingBaselineIsAccepted(t *testing.T) {
	if err := stagingConfig().Validate(); err != nil {
		t.Fatalf("a valid staging config must pass: %v", err)
	}
}

func TestProductionDefaultIsNotGuarded(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Env = envProduction
	if err := cfg.Validate(); err != nil {
		t.Fatalf("production must keep its current behaviour: %v", err)
	}
}

// Every row is a configuration a staging process must refuse to boot with.
func TestStagingRefusesUnsafeConfig(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"execution enabled", func(c *Config) { c.ExecutionEnabled = true }, "EXECUTION_ENABLED"},
		{"mainnet network", func(c *Config) { c.ExecutionNetwork = networkMainnet }, "EXECUTION_NETWORK"},
		{"empty network", func(c *Config) { c.ExecutionNetwork = "" }, "EXECUTION_NETWORK"},
		{"placeholder secret", func(c *Config) { c.SessionSecret = defaultSessionSecret }, "SESSION_SECRET"},
		{"short secret", func(c *Config) { c.SessionSecret = "short" }, "SESSION_SECRET"},
		{"sqlite backend", func(c *Config) {
			c.Backend = DialectSQLite
			c.DatabaseURL = ""
		}, "ONDA_DB_BACKEND"},
		{"empty database url", func(c *Config) { c.DatabaseURL = "" }, "DATABASE_URL"},
		{"production database", func(c *Config) {
			c.DatabaseURL = "postgres://onda:pw@pg-onda-prod.postgres.database.azure.com:5432/onda_stg?sslmode=verify-full"
		}, "ONDA_STAGING_DB_HOSTS"},
		{"database host override", func(c *Config) { c.DatabaseURL += "&host=prod.invalid" }, "DATABASE_URL"},
		{"database malformed URL", func(c *Config) { c.DatabaseURL = "postgres://test:synthetic-marker%ZZ@pg:5432/onda_stg" }, "DATABASE_URL"},
		{"no host allowlist", func(c *Config) { c.StagingDBHosts = nil }, "ONDA_STAGING_DB_HOSTS"},
		{"mainnet rpc", func(c *Config) { c.RPCURL = "https://api.mainnet-beta.solana.com" }, "SOLANA_RPC_URL"},
		{"wallet rpc not devnet", func(c *Config) { c.WalletDevnetRPCURL = "https://api.mainnet-beta.solana.com" }, "WALLET_DEVNET_RPC_URL"},
		{"wallet rpc wrong host with devnet marker", func(c *Config) { c.WalletDevnetRPCURL = "https://rpc.invalid/?api-key=synthetic-marker-devnet" }, "WALLET_DEVNET_RPC_URL"},
		{"mainnet fallback", func(c *Config) { c.RPCFallback = "https://solana-rpc.publicnode.com" }, "SOLANA_RPC_FALLBACK_URL"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := stagingConfig()
			tc.mutate(cfg)
			err := cfg.Validate()
			if err == nil {
				t.Fatalf("staging accepted an unsafe config (%s)", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not name %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "synthetic-marker") {
				t.Fatal("config error exposed a credential")
			}
		})
	}
}

func TestUnknownEnvIsRejected(t *testing.T) {
	cfg := stagingConfig()
	cfg.Env = "stging"
	if err := cfg.Validate(); err == nil {
		t.Fatal("a typo in ONDA_ENV must not fall back to production")
	}
}

// TestHealthPublishesEnvironmentAndNetwork pins the two fields the staging smoke
// test reads: without them a deploy cannot prove it is a devnet rehearsal.
func TestHealthPublishesEnvironmentAndNetwork(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Env = envStaging
	cfg.ExecutionNetwork = networkDevnet
	app, err := New(cfg, testDBTarget(t), &NewFixtureUpstream().Upstream)
	if err != nil {
		t.Fatalf("open app: %v", err)
	}
	defer app.Close()
	w := httptest.NewRecorder()
	app.handleHealth(w, httptest.NewRequest("GET", "/health", nil))
	if w.Code != 200 {
		t.Fatalf("/health returned %d", w.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode /health: %v", err)
	}
	if body["env"] != envStaging || body["network"] != networkDevnet {
		t.Fatalf("/health must publish env and network: %v", body)
	}
	if body["executionEnabled"] != false {
		t.Fatalf("staging /health must report execution disabled: %v", body["executionEnabled"])
	}
}

func TestDefaultConfigReadsStagingEnv(t *testing.T) {
	t.Setenv("ONDA_ENV", " Staging ")
	t.Setenv("EXECUTION_NETWORK", networkDevnet)
	t.Setenv("ONDA_STAGING_DB_HOSTS", "pg-onda-stg.postgres.database.azure.com, localhost")
	t.Setenv("SESSION_SECRET", strings.Repeat("k", 40))
	t.Setenv("ONDA_DB_BACKEND", "postgres")
	t.Setenv("DATABASE_URL", "postgres://onda:pw@pg-onda-stg.postgres.database.azure.com:5432/onda_stg?sslmode=verify-full")
	t.Setenv("SOLANA_RPC_FALLBACK_URL", "")
	t.Setenv("SOLANA_RPC_URL", "https://api.devnet.solana.com")

	cfg := DefaultConfig()
	if cfg.Env != envStaging {
		t.Fatalf("ONDA_ENV was not normalised: %q", cfg.Env)
	}
	if len(cfg.StagingDBHosts) != 2 {
		t.Fatalf("host allowlist not parsed: %v", cfg.StagingDBHosts)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("a staging config from the environment must pass: %v", err)
	}
}
