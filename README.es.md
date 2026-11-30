[English](README.md) | Español

# Onda API

**Your own personal broker.** (*Tu broker personal.*) Onda es un agente inversor en lenguaje natural que compra acciones y ETFs tokenizados (xStocks) desde una wallet cripto detrás de una compuerta de confirmación. Este repositorio es el **backend**: la API HTTP, el servidor MCP y la compuerta de confirmación.

**Versión 0.13.1** · Preview en vivo: https://onda.wonderfulsky-b50ff12c.eastus.azurecontainerapps.io/ · Demo interna, **solo ejecución paper** (`EXECUTION_ENABLED=false`). Nada de esto es asesoramiento financiero.

## Cómo se relacionan los tres repositorios

Onda vivía en un monorepo (`meschinidino/agent-trading`, último commit del monorepo `6c38979`, v0.13.1). Ahora son tres repositorios que conservan la historia de cada ruta movida:

| Repositorio | Qué contiene | Versión |
| --- | --- | --- |
| [`ondagent/api`](https://github.com/ondagent/api) (este) | Backend en Go (`backend-go/`), scaffold del agente Eve, imagen Go, overlay kind, specs | 0.13.1 |
| [`ondagent/web`](https://github.com/ondagent/web) | Cliente Vite + TypeScript (UI Terminal amable) y la guía de desarrollo local | 0.13.1 |
| [`ondagent/landing`](https://github.com/ondagent/landing) | Landing estática para Cloudflare Pages (proyecto `onda`) | 0.1.0 |

`web` consume esta API; `landing` solo enlaza a la app. El acoplamiento es un **contrato versionado**: este repo publica [`docs/contract/api-contract.json`](docs/contract/api-contract.json) (rutas, guardas de auth, tools MCP) junto a las specs, y `web` declara la versión de API que apunta (`onda.apiVersion`) y verifica en su CI las rutas que llama contra ese archivo. El preview sirve Web desde el origen de la API. Este repositorio puede empaquetar un dist de Web precompilado y verificado, sin compilarlo. Ver [Contrato](docs/contract/README.md) y [Deploy](deploy/README.md).

## Inicio rápido (backend Go, modo paper)

Requisitos: Go 1.24 o superior e internet (las cotizaciones y la verificación del registry llaman a Jupiter y a RPC de Solana en vivo; el tier sin clave de Jupiter tiene rate limit, así que un arranque puede pedir reintento).

```bash
git clone https://github.com/ondagent/api
cd api/backend-go
go test ./... -short -count=1     # pruebas offline, solo fixtures
mkdir -p data
PORT=3001 \
DATABASE_PATH=./data/app.sqlite \
EXECUTION_ENABLED=false EXECUTION_MODE=paper AGENT_MODE=parser \
PUBLIC_BASE_URL=http://localhost:5173 \
SESSION_SECRET="$(openssl rand -hex 32)" \
go run ./cmd/onda-api
curl -s http://127.0.0.1:3001/health
```

La API no carga `.env`: exportá las variables en tu shell (están documentadas en [`.env.example`](.env.example)). Flags opcionales, todos apagados por defecto: `MCP_ENABLED`, `MCP_OAUTH_ENABLED`, `DEMO_MODE_ENABLED`, `PAPER_PLAN_ENABLED`. **`EXECUTION_ENABLED` tiene que seguir en `false`**: todo fill es una fila paper del ledger tras una simulación real en mainnet.

Para manejar la API desde la UI, corré [`ondagent/web`](https://github.com/ondagent/web) con `ONDA_API_TARGET=http://127.0.0.1:3001` (su README y `docs/dev-setup.md` traen los pasos).

### Correr el MCP de Onda en local

Levantá la API con `MCP_ENABLED=true` y `PUBLIC_BASE_URL=http://localhost:5173`, creá un token en la web (Settings → Agentes externos (MCP)) y apuntá un cliente MCP a `http://localhost:3001/mcp` con `Authorization: Bearer <token>`. Expone siete tools (`onda_list_assets`, `onda_get_asset_info`, `onda_get_portfolio`, `onda_get_limits`, `onda_quote_swap`, `onda_propose_trade`, `onda_get_confirmation`); ninguna puede confirmar ni ejecutar, la firma ocurre siempre en la sesión web de Onda. Detalle: [`docs/specs/07-onda-mcp.md`](docs/specs/07-onda-mcp.md).

## Qué hay en este repositorio

| Ruta | Qué es |
| --- | --- |
| `backend-go/` | Implementación Go de la API (SQLite en Go puro, sin CGO), suite de paridad e informe de migración ([`MIGRATION-REPORT.md`](backend-go/MIGRATION-REPORT.md)) |
| `agent/` | Scaffold del agente Eve 1.5.0; el chat usa el parser determinístico por defecto (`AGENT_MODE=parser`) |
| `deploy/` | `Dockerfile.go` (imagen Go sin root), runbook de Azure, overlay kind en `deploy/k8s/` |
| `docs/specs/`, `docs/roadmap.md` | Paquete de specs y vista de entrega (español) |
| `docs/contract/` | Contrato HTTP/MCP versionado y legible por máquina |
| `tools/devnet-rehearsal/`, `scripts/` | Ensayo aislado en devnet y script e2e en vivo |

La compuerta de confirmación vive en el backend y es idempotente: `proposed → pending_confirmation → executing → executed/failed`, una confirmación pendiente por usuario, un TTL único de `min(60s, quote 30s)` y un audit log append-only con cadena de hashes. El agente propone; el backend dispone.

## CI

`.github/workflows/ci.yml` corre en PRs y pushes a `main`: formato, vet, contratos offline y render de kind en paralelo con el build y smoke offline de la imagen no-root.

## Deploy

El [runbook de release](deploy/README.md) documenta el puente de Front del mismo origen, la preparación manual del candidato, la promoción por digest y el rollback Go con un solo escritor. CI no despliega.

## Contribuir y licencia

Ver [`CONTRIBUTING.md`](CONTRIBUTING.md). Las specs y docs de producto están en español; el código y el README principal, en inglés. Licencia Apache 2.0, ver [`LICENSE`](LICENSE).
