# 11 — Swaps genéricos y política de transacción (E4)

Contrato C0 · estado **unstable** hasta que E4 cierre. Detrás de `FEATURE_SWAPS_GENERIC` (`false` por default). **Ninguna ruta real se habilita en esta etapa**: `EXECUTION_ENABLED=false` sigue siendo la regla y `EXECUTION_NETWORK=devnet`.

## Objetivo

Generalizar el catálogo de mints y habilitar la venta, y **cerrar la contradicción con agent-trading#36**: hoy `VerifySignedTransaction` (`chain.go:197`) prueba que el mensaje firmado es el que el servidor armó, pero no acota sus efectos. Antes de cualquier swap real, la decisión de aceptar una transacción pasa por una política auditada: parseo, allowlist de programas, cuentas con permiso de cambiar saldo y simulación de deltas.

## Alcance

- Catálogo versionado de mints permitidos (reemplaza el registry hardcodeado de 4 activos).
- Venta (`side:"sell"`), hoy rechazada con `REAL_SELL_UNSUPPORTED`, incluida la cotización.
- **Política de transacción** (`txpolicy.go`): `Evaluate(quote, tx, wallet) → veredicto` con allowlist de programas, instrucciones permitidas y deltas simulados de **todas** las cuentas del usuario.
- Error tipado `TX_POLICY_VIOLATION` y su exposición en `GET /api/v1/confirmations/{id}` → `policy`.

## Fuera de alcance

- Rutas reales encendidas, mainnet, quote mainnet con firma o envío.
- Jupiter en devnet: **Jupiter no cotiza devnet**, así que el camino se ensaya contra fixtures y contra simulación de solo lectura. No se promete un pool devnet (no verificado).
- MEV/prioritization fee avanzado, route splitting propio, DCA.

## Catálogo

`GET /api/v1/catalog` (`public`, `FEATURE_SWAPS_GENERIC`):

```json
{ "catalogVersion": "2026-12-01.1", "network": "devnet",
  "items": [{ "mint": "So1111…1112", "symbol": "SOL", "decimals": 9, "tradable": true, "sellable": true, "source": "native" },
            { "mint": "4zMM…ncDU", "symbol": "USDC", "decimals": 6, "tradable": true, "sellable": true, "source": "spl" }],
  "pairs": [{ "inMint": "USDC", "outMint": "SOL", "minUsd": 1, "maxUsd": 15 }] }
```

- `catalogVersion` es una constante del binario (`catalog.go`) y aparece en cada quote: un catálogo que cambia sin cambiar la versión hace fallar el test de catálogo.
- `GET /api/v1/assets` (existente) suma los campos `tradable`/`sellable` leídos del catálogo, sin romper la forma actual.
- Un mint fuera del catálogo → `ASSET_NOT_IN_REGISTRY` 404 (código existente).

## Política de transacción

```mermaid
flowchart LR
  Q[Jupiter /order] --> P[parse: programas + instrucciones + cuentas]
  P --> A{programas en allowlist?}
  A -- no --> V[TX_POLICY_VIOLATION]
  A -- sí --> S[simulateTransaction]
  S --> D{deltas de TODAS las cuentas del usuario}
  D -- fuera de lo esperado --> V
  D -- ok --> O[quote vinculante: minOut, fee payer, sin instrucciones extra]
  O --> G[gate: present / confirm / submit]
```

Reglas, cada una con al menos un test negativo:

1. **Programas permitidos** (allowlist cerrada, por red): `Jupiter v6`, `Token` y `Token-2022`, `Associated Token Account`, `System`, `Compute Budget`. Cualquier otro program id en la tx → violación. Allowlist en `txpolicy.go`, sin override por env (el registry hoy tampoco lo tiene).
2. **Instrucciones permitidas**: transfer, transferChecked, close account solo de cuentas del propio usuario y solo si la política lo declara, approve/revoke **prohibidos**, setAuthority prohibido, delegate prohibido.
3. **Cuentas con permiso de cambiar saldo**: exactamente `[wallet del usuario, ATA de origen, ATA de destino, cuenta de fee]`. Un `TokenDelta` sobre cualquier otra cuenta → violación (esto es el hueco que #36 señaló).
4. **Simulación**: `simulateTransaction` con `sigVerify:false`; si la simulación falla o no devuelve `err:null` → `TX_POLICY_VIOLATION` con el log.
5. **minOut vinculante**: `postAmount >= minOut` para el mint de salida; el resto de los deltas debe ser `<= 0` para los mints de entrada y `0` para cualquier otro.
6. **Veredicto publicado**: `GET /api/v1/confirmations/{id}` agrega `policy: { verdict:"ok"|"violation", programs:[…], balanceDeltas:[…], reasons:[…], simulatedAt }` para que la UI muestre los efectos antes de firmar.

Códigos: `TX_POLICY_VIOLATION` 409 (con `details.reasons`), `POLICY_UNAVAILABLE` 503 (no se pudo simular: **no** se degrada a "permitir sin simular").

## Compra y venta

`POST /api/v1/quotes` (existente) acepta `side:"sell"` con `symbol` y `amountUsd`. Reglas nuevas:

- La venta consume el **mismo** contador diario (spec 13) por el monto valuado en USD.
- La valuación USD en venta usa catálogo + Jupiter `price/v3` (solo lectura); sin precio → `PRICE_UNAVAILABLE` 503.
- En devnet, cualquier camino real responde `JUPITER_DEVNET_UNAVAILABLE` 503 (existente): la etapa no habilita rutas reales, solo la cotización paper y la política.

## Modelo de datos (migración `0007_asset_catalog.sql`)

- `asset_catalog(version TEXT, mint TEXT, symbol TEXT, decimals INT, tradable INT, sellable INT, source TEXT, PRIMARY KEY(version, mint))`, sembrada con la versión vigente (aditiva: tabla nueva, sin tocar `quotes`).
- `quote_policy(quote_id PRIMARY KEY, verdict TEXT, reasons TEXT, programs TEXT, deltas TEXT, simulated_at TEXT)` para persistir el veredicto que se muestra en el gate.

## Pruebas

Transacciones **maliciosas sintéticas** (fixtures base64 construidos en el test, sin red):

| Clase | Qué se arma | Esperado |
|---|---|---|
| delegate/approve | `Approve` con delegate = atacante | `TX_POLICY_VIOLATION` (`approve_not_allowed`) |
| cierre de cuentas | `CloseAccount` de un ATA ajeno | violación |
| transferencia extra | transfer adicional hacia atacante | violación (`unexpected_balance_delta`) |
| programa fuera de allowlist | instrucción a un program id desconocido | violación (`program_not_allowed`) |
| subentrega | simulación con `minOut` no alcanzado | violación (`min_out_not_met`) |
| fee payer distinto | fee payer ≠ wallet atada | violación |
| simulación caída | RPC `simulateTransaction` con error | `POLICY_UNAVAILABLE` 503, no se permite |
| caso limpio | swap USDC→SOL canónico | `verdict:"ok"` |

Más: venta paper, catálogo versionado (mismo `catalogVersion` ⇒ mismo contenido), `sellable:false` rechazado, y que **ninguna** ruta real quede habilitada (el listado de rutas reales no cambia).

## Riesgos

| Riesgo | Mitigación |
|---|---|
| Tx de Jupiter con efectos fuera de `minOut` (#36) | política completa + tests negativos por clase |
| Token falso (mint spoofing) | catálogo por mint exacto, sin búsqueda por símbolo |
| Price impact alto | umbral existente del 3 % en `CreateQuote` |
| MEV/slippage | `SLIPPAGE_BPS` configurable por ambiente |
| Degradar a "sin política" | `POLICY_UNAVAILABLE` es falla cerrada, nunca permiso |
