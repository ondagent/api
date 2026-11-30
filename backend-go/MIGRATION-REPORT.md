# Migración del backend de Onda de Node/TypeScript a Go

> Informe histórico de la migración. Los comandos y estados siguientes describen ese corte, no la operación actual. Ver el [runbook Go](../deploy/README.md).

Estado al momento del informe: **borrador, paridad verificada contra `main` v0.10.1 con la salvedad del PR #36**.
Node sigue siendo el runtime desplegado; nada de esto se aplicó a Azure, ni cambió flags,
ni tocó la base de datos de producción. `VERSION` queda en **0.10.1**.

## Qué se portó

`backend-go/` es un target Go independiente que sirve la misma superficie externa que
`apps/api` (Fastify). Se conservan:

- **Rutas y envelopes**: los 38 paths de `apps/api/src` (health, assets, auth, wallets,
  connected-wallet, quotes, chat, confirmations, portfolio, transactions, settings,
  demo, `/mcp`, discovery OAuth, authorize/token/revoke). Errores siempre
  `{"error":{"code","message"}}` con los status actuales; ownership 404 (nunca 403).
- **Sesiones y CSRF**: cookie `session` HttpOnly + `SameSite=Lax` + `path=/`, sesión
  server-side de 8 h, `x-csrf-token` obligatorio en todo POST/DELETE, demo con la misma
  cookie y vencimiento propio.
- **Gate de confirmación**: `proposed → pending_confirmation → confirmed → executing →
  executed|failed`, `rejected`, `expired`, `superseded`; `expires_at = presented_at +
  min(GATE_TTL_MS, 30 s)`; supersede al proponer; idempotencia por estado y por quote;
  claim atómico con lease de 60 s; 409 exactos, incluido `confirmation_expired` en
  minúscula; ejecución paper fail-closed (`EXECUTION_NOT_IMPLEMENTED_IN_MVP`,
  `NO_TRANSACTION`, `SIMULATION_*`).
- **Cadenas de hash**: `audit_log` y `confirmations` con
  `sha256(prev + "|" + JSON.stringify({...}))` y génesis `"GENESIS"`. El escritor JSON
  ordenado de Go reproduce los bytes de `JSON.stringify` (orden de claves, números,
  escapes), que es lo que hace verificable la cadena existente.
- **MCP**: `/mcp` stateless con respuesta JSON, 7 tools sin autoridad de ejecución,
  mismos títulos/descripciones/`inputSchema` (draft-07 + `required` + `execution.
  taskSupport: forbidden`), mismo mapeo de errores de tool, scopes cerrados, tokens
  opacos `onda_mcp_…` guardados como sha256, TTL 90 días, revocación y vencimiento que
  expiran las confirmaciones pendientes propuestas con ese token.
- **OAuth 2.1**: discovery RFC 9728/8414, DCR público (1–5 redirects https/loopback),
  authorize con PKCE S256 y consentimiento con sesión+CSRF, códigos de 60 s de un solo
  uso, refresh con rotación donde el replay revoca el grant, revoke RFC 7009, y todo el
  conjunto apagado con 404 cuando `MCP_OAUTH_ENABLED=false`.
- **SSE**: `GET /api/v1/events` autenticado por cookie, `ready` + snapshot `quotes`,
  tick de precios cada 12 s solo con clientes, heartbeat cada 20 s que revalida la sesión
  y cierra streams revocados, eventos `confirmation`/`portfolio` solo al dueño.
- **Demo (DIN-44)**: usuario efímero con 1000 USDC paper, 24 h, 1 token MCP, dominio
  reservado, sin OAuth para demos, barrido que borra sus filas y conserva el audit.
- **Jupiter/RPC server-side**: `/swap/v2/order` por pedido con taker = agent wallet,
  `price/v3` con cache 60 s que no cachea vacíos, `tokens/v2/search` fail-soft, impacto
  >1 % warning y >3 % rechazo, quote de 30 s. RPC con fallback y reintentos.

## Decisiones técnicas

**Driver SQLite: `modernc.org/sqlite` (sin CGO).** Es un port puro-Go del motor SQLite:
lee y escribe el mismo formato de archivo que `node:sqlite`, respeta `busy_timeout` y el
journal existente, y elimina la cadena de compilación C del runtime. Con `CGO_ENABLED=0`
el binario es estático (útil para distroless). Alternativa considerada: `github.com/
mattn/go-sqlite3`, que exige CGO y un toolchain C en la imagen; se descartó por eso.

**Estado en memoria igual que Node.** Rate limits por usuario/IP/token, el presupuesto de
300 quotes/hora y el `clientInfo` MCP por token viven en memoria del proceso en las dos
implementaciones. No se "mejoró" a Redis: cambiaría el comportamiento observable y el
modelo de despliegue.

**Nada de ORM ni framework HTTP.** `http.ServeMux` con patrones por método basta para las
38 rutas; el resto es stdlib. Menos dependencias, diff revisable.

**Los tests degradan a rápido.** `go test ./... -short` corre en ~6 s y no toca la red
(fixtures de `apps/api/test/setup.ts` portadas a un transport inyectable). El probe de
SSE de 93 s queda fuera de `-short`.

## Verificación (evidencia ejecutada en esta rama)

| Probe | Comando | Resultado |
| --- | --- | --- |
| Build + vet + gofmt | `go vet ./... && go build ./...` | limpio |
| Suite offline | `go test ./... -short` | ok, ~6 s (38 tests) |
| SSE largo | `go test -run TestSSELongLived` | stream vivo **1m32s**, 18 heartbeats, 47 ticks |
| Cadena escrita por Node verificada por Go | `TestAuditChainFromNodeVerifiesAndExtends` | chain ok, extensión Go verificada, payloads numéricos ida y vuelta |
| Cadena escrita por Go verificada por Node | `scripts/parity-probe.sh` paso 3 | `auditChainOk: true`, 5 filas |
| argon2 Node→Go | `TestArgon2NodeHashVerifiesInGo` | hash `$argon2id$v=19$m=65536,t=3,p=4$…` de npm `argon2` verifica |
| SQLite existente | `TestOpenDbExistingKeepsJournalMode` | WAL existente respetado con `SQLITE_JOURNAL_MODE=DELETE` |
| Lock ajeno | `TestOpenDbBusyBudgetExpires` | `DB_BUSY` dentro del budget, abre al liberarse |
| 0 bytes / archivo corrupto | `TestOpenDbZeroByteFileRecreated`, `TestOpenDbCorruptFileIsNeverDeleted` | recrea el vacío, no borra el corrupto |
| Shadow Node↔Go | `TestShadowParity` | **76/76 pasos idénticos** (status, body normalizado, cookies) |
| Inventario de rutas | `TestNodeRouteInventory` | 38 rutas, mismos guards |
| Binario estático + SPA | `CGO_ENABLED=0 go build ./cmd/onda-api` con `SERVE_WEB=true` | ELF estático, `/` y deep links 200 HTML, assets 200, `/api/*` 404 JSON |

Detalle del shadow probe: 76 requests sobre las dos implementaciones, mismo orden, con
ids/timestamps/tokens normalizados; cubre health, assets, register/login/me/logout,
wallets, depósito, quotes, chat (saldo, aclaraciones, fuera de registry, compra),
present/confirm/reject/supersede/idempotencia, portfolio, transactions, tokens MCP,
tools/list y las 7 tools, revocación con expiración de pendientes, discovery OAuth,
DCR inválido, authorize con client desconocido y logout con y sin CSRF.

## Lo que NO está verificado / fuera de alcance

- **PR #36 (ejecución real)**: excluido por pedido. `EXECUTION_ENABLED=true` sigue
  fallando cerrado en ambos backends.
- **Jupiter/RPC reales**: la paridad de `/swap/v2/order`, `price/v3` y
  `simulateTransaction` está probada a nivel de contrato HTTP con fixtures, no contra el
  proveedor. Ningún test ejecuta red. Una salvedad declarada: al levantar el binario para
  probar el SPA, el `bootCheck` fail-closed hizo 4 lecturas `tokens/v2/search` contra
  Jupiter real (solo metadata de tokens, sin firma, sin transacción, sin dinero); el
  chequeo de boot es parte del contrato de arranque de Node y no se `bypasseó`.
- **Cliente MCP interactivo**: no se ejecutó un cliente MCP real (Claude/Cursor) contra
  el Go; la paridad de `tools/list`, `tools/call` y errores está en fixtures. Tampoco se
  probó con navegador el flujo de consentimiento OAuth, solo su HTML/headers y el flujo
  programático completo.
- **Deploy**: no se construyó ni publicó imagen, no se tocó Container Apps, ni Azure
  Files, ni la DB viva. El plan de rollout lo lleva Infra.
- **Navegador**: el SPA se sirvió desde el binario Go (contenido y fallback verificados
  por HTTP), pero no se recorrió el flujo de firma con un navegador real contra el Go.
- **Diferencias conocidas, deliberadas**: los mensajes de error de JSON inválido no
  reproducen el texto interno de V8 (`Expected property name…`); el envelope y el status
  (500) sí coinciden. Los logs de boot son distintos (mismo contenido, otro formato).

## Rollout (propuesta, no ejecutada)

1. Validar este PR en CI (job `go` en `.github/workflows/ci.yml`).
2. Construir la imagen multi-stage `golang:1.24-bookworm` → `gcr.io/distroless/static`,
   copiando `apps/web/dist` para `SERVE_WEB`. Comandos exactos en `deploy/README.md`.
3. Canary: levantar la imagen Go con una **copia** del volumen (no la DB viva), comparar
   `/health`, assets, portfolio y una compra paper contra la revisión Node.
4. Cambio de revisiones con la transición ordenada de siempre (desactivar la vieja,
   activar la nueva sola) por el storage SMB.
5. Rollback: mantener la imagen Node publicada; volver a la revisión anterior. El formato
   de DB es el mismo, así que un rollback no pierde datos.

## Cómo reproducir

```bash
cd backend-go
go test ./... -short
./scripts/parity-probe.sh          # agrega los cruces Node↔Go (requiere pnpm install + build)
```
