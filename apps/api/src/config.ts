export const config = {
  port: Number(process.env.PORT || 3001),
  sessionSecret: process.env.SESSION_SECRET || "dev-only-change-me-at-least-32-chars!!",
  databasePath: process.env.DATABASE_PATH || "./data/app.sqlite",
  rpcUrl: process.env.SOLANA_RPC_URL || "https://api.mainnet-beta.solana.com",
  rpcFallback: process.env.SOLANA_RPC_FALLBACK_URL || "https://solana-rpc.publicnode.com",
  walletDevnetRpcUrl: process.env.WALLET_DEVNET_RPC_URL || "https://api.devnet.solana.com",
  agentWallet: process.env.AGENT_WALLET_ADDRESS || "DbjQkyag5Fnb8tbWe2BFWFAXmYrn6qAWDqk5Uqv2pCcu",
  simulationProofTaker: process.env.SIMULATION_PROOF_TAKER || "2AQdpHJ2JpcEgPiATUXjQxA8QmafFegfQwSLWSprPicm",
  executionEnabled: process.env.EXECUTION_ENABLED === "true",
  executionMode: process.env.EXECUTION_MODE || "paper",
  agentMode: process.env.AGENT_MODE || "parser",
  gateTtlMs: Number(process.env.GATE_TTL_MS || 60000),
  slippageBps: Number(process.env.SLIPPAGE_BPS || 50),
  paperFaucetCapUsd: Number(process.env.PAPER_FAUCET_CAP_USD || 1000),
  paperPerProposalCapUsd: Number(process.env.PAPER_PER_PROPOSAL_CAP_USD || 25),
  paperDailyCapUsd: Number(process.env.PAPER_DAILY_CAP_USD || 50),
  mcpEnabled: process.env.MCP_ENABLED === "true",
  // Roadmap 1.3: OAuth 2.1 authorization server for the MCP. Off by default; the 90-day API tokens work either way.
  mcpOauthEnabled: process.env.MCP_OAUTH_ENABLED === "true",
  mcpOauthRegisterPerHour: Number(process.env.MCP_OAUTH_REGISTER_PER_HOUR || 10),
  mcpOauthAccessTtlSec: Number(process.env.MCP_OAUTH_ACCESS_TTL_SEC || 3600),
  publicBaseUrl: (process.env.PUBLIC_BASE_URL || "http://localhost:5173").replace(/\/$/, ""),
  mcpContractVersion: "1.0.0",
  // DIN-25/DIN-30 (AGEN-28/AGEN-31/AGEN-34): SQLite on Azure Files (SMB). busy_timeout
  // must precede journal_mode; SQLITE_JOURNAL_MODE chooses the mode only for NEW
  // databases and defaults to DELETE (rollback journal, no persistent -wal/-shm files,
  // no WAL lock for a second revision to collide with). An existing database keeps its
  // own mode (never forced at boot). Local disk may opt into WAL for new DBs with
  // SQLITE_JOURNAL_MODE=WAL. Invalid values fall back to DELETE with a warning.
  sqliteBusyTimeoutMs: Number(process.env.SQLITE_BUSY_TIMEOUT_MS || 5000),
  // DIN-30: on top of each attempt's busy_timeout, openDb retries the whole open+init
  // sequence with backoff for up to this budget (default ~30s), to ride out the revision
  // transitions on Azure Files where a stale SMB lock can outlive a single busy window.
  sqliteBootBudgetMs: Number(process.env.SQLITE_BOOT_BUDGET_MS || 30000),
  sqliteJournalMode: ((): "WAL" | "DELETE" | "TRUNCATE" | "PERSIST" | "MEMORY" | "OFF" => {
    // Applies ONLY when creating a NEW database (DIN-30): an existing DB keeps the
    // journal mode it already has. Invalid values fall back to DELETE with a warning.
    const raw = String(process.env.SQLITE_JOURNAL_MODE || "DELETE");
    const v = raw.trim().toUpperCase();
    if ((["WAL", "DELETE", "TRUNCATE", "PERSIST", "MEMORY", "OFF"] as const).includes(v as any)) return v as any;
    console.warn(`[db] WARNING: invalid SQLITE_JOURNAL_MODE=${JSON.stringify(raw)}; falling back to DELETE (applies only when creating a new database)`);
    return "DELETE";
  })(),
  mcpTokenTtlDays: 90,
  // DIN-44: sesión demo efímera de un clic (paper). Apagada por defecto: sin la env, las rutas /api/v1/demo/* responden 404.
  // DIN-44: detrás de un ingress (Azure Container Apps) req.ip es el proxy; con TRUST_PROXY=true el rate limit por IP usa X-Forwarded-For.
  trustProxy: process.env.TRUST_PROXY === "true",
  demoModeEnabled: process.env.DEMO_MODE_ENABLED === "true",
  demoTtlHours: Number(process.env.DEMO_TTL_HOURS || 24),
  demoFundsUsd: 1000,
  demoPerIpPerHour: Number(process.env.DEMO_PER_IP_PER_HOUR || 3),
  demoMaxActive: Number(process.env.DEMO_MAX_ACTIVE || 200),
  demoMaxTokens: 1,
  // Roadmap 1.1 (DIN-35): SSE. Tick de precios sobre el cache Jupiter de 60s y
  // heartbeat para proxies. Sin env nueva salvo estos dos con default seguro.
  ssePriceTickMs: Number(process.env.SSE_PRICE_TICK_MS || 12000),
  sseHeartbeatMs: Number(process.env.SSE_HEARTBEAT_MS || 20000),
  serverVersion: "0.10.1",
};
