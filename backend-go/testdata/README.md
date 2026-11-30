# Offline compatibility fixtures

- `http-contract-v0.10.1.json` is the unchanged 76-request transcript captured from Fastify with synthetic upstreams when the Go port was written. The Go test compares all statuses, cookie names and canonicalized bodies. Only unstable IDs, timestamps, generated credentials and presentation values are normalized by its replay rules.
- `seed-app.sqlite` and `fixtures.json` are the synthetic Fastify SQLite seed and expected account hash and audit-chain values from the same migration. Go must open a private copy, verify and extend the chain, and read the original records through HTTP.

The generators are available in history; they're not part of the Go build or required to run the fixtures. Keep this historical baseline independent of the implementation. Add a dedicated Go assertion and update the published route/MCP contract for an intentional behavior change; don't re-record the old expected responses from the code under test. Never use a production database or captured real credentials.
