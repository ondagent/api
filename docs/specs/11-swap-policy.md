# 11 — Swaps genéricos y política de transacción (E4)

Contrato C0 · estado **unstable** hasta que E4 cierre. Detrás de `FEATURE_SWAPS_GENERIC` (`false` por default). **Ninguna ruta real se habilita en esta etapa**: `EXECUTION_ENABLED=false` sigue siendo la regla y `EXECUTION_NETWORK=devnet`.

## Objetivo

Generalizar el catálogo de mints y habilitar la venta, y **cerrar la contradicción con agent-trading#36**: hoy `VerifySignedTransaction` (`chain.go:197`) prueba que el mensaje firmado es el que el servidor armó, pero no acota sus efectos. Antes de cualquier swap real, la decisión de aceptar una transacción pasa por una política auditada: parseo, allowlist de programas, cuentas con permiso de cambiar saldo y simulación de deltas.

## Alcance

- Catálogo versionado de mints permitidos (reemplaza el registry hardcodeado de 4 activos).
- La venta paper ya existe; la venta con firma de wallet sigue rechazada con `REAL_SELL_UNSUPPORTED` y queda para la etapa siguiente: esta etapa cierra la política, no la venta real.
- **Política de transacción** (`txpolicy.go`): `evaluatePolicy(tx, wallet, minOut) → veredicto` con allowlist de programas, instrucciones permitidas, control de destinatarios y deltas simulados de **todas** las cuentas del usuario que la transacción toca.
- Error `TX_POLICY_VIOLATION` y su exposición en `GET /api/v1/confirmations/{id}` → `policy`.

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
3. **Cuentas con permiso de cambiar saldo**: se vigilan el origen y el destino de cada transfer/transferChecked. Cada uno debe pertenecer al usuario o a la vault de Jupiter v6; una cuenta de cualquier otro dueño → `transfer_to_foreign_account`. Las cuentas del usuario tocadas tienen que ser exactamente dos (entrada y salida): cualquier otra → `unexpected_wallet_accounts` (esto es el hueco que #36 señaló).
4. **Simulación**: `simulateTransaction` con `sigVerify:false` y `accounts` para las dos cuentas vigiladas; si la simulación falla o no devuelve `err:null` → `TX_POLICY_VIOLATION` con el log. Sin estado posterior de una cuenta vigilada → `POLICY_UNAVAILABLE`.
5. **minOut vinculante**: se lee el saldo previo (`getTokenAccountBalance`) y se compara con el posterior que devuelve la simulación: el origen tiene que bajar (`input_did_not_decrease`) y el destino subir hasta al menos `minOut` (`output_did_not_increase`, `min_out_not_met`).
6. **Veredicto publicado**: `GET /api/v1/confirmations/{id}` agrega `policy: { verdict:"ok"|"violation", programs:[…], balanceDeltas:[…], reasons:[…], simulatedAt }` para que la UI muestre los efectos antes de firmar.

Códigos: `TX_POLICY_VIOLATION` (la confirmation falla con `error_code` y el detalle en la auditoría, sin enviar nada), `POLICY_UNAVAILABLE` 503 (no se pudo leer la transacción, las cuentas o el cluster: **no** se degrada a "permitir sin simular" ni "permitir sin verificarse", y la confirmation se cierra como fallida para que un reintento no conteste `confirmed` sin nada que firmar).

## Compra y venta

`POST /api/v1/quotes` (existente) acepta `side:"sell"` con `symbol` y `amountUsd`. Reglas nuevas:

- La venta consume el **mismo** contador diario (spec 13) por el monto valuado en USD.
- La valuación USD en venta usa catálogo + Jupiter `price/v3` (solo lectura); sin precio → `PRICE_UNAVAILABLE` 503.
- En devnet, cualquier camino real responde `JUPITER_DEVNET_UNAVAILABLE` 503 (existente): la etapa no habilita rutas reales, solo la cotización paper y la política.

## Modelo de datos (migración `0008_asset_catalog.sql`)

- `asset_catalog(version TEXT, mint TEXT, symbol TEXT, decimals INT, tradable INT, sellable INT, source TEXT, PRIMARY KEY(version, mint))`, sembrada con la versión vigente (aditiva: tabla nueva, sin tocar `quotes`).
- `quote_policy(quote_id PRIMARY KEY, verdict TEXT, reasons TEXT, programs TEXT, deltas TEXT, simulated_at TEXT)` para persistir el veredicto que se muestra en el gate. `deltas` guarda hoy `[]`: los deltas simulados viajan en la respuesta, no en la tabla.
- `ExpectedPostgresSchemaVersion` pasa a `0008_asset_catalog`; el down revierte solo esta migración.

## Pruebas

Transacciones **maliciosas sintéticas** (fixtures base64 construidos en el test, sin red):

| Clase | Qué se arma | Esperado |
|---|---|---|
| delegate/approve | `Approve` con delegate = atacante | `TX_POLICY_VIOLATION` (`approve_not_allowed`) |
| cierre de cuentas | `CloseAccount` de un ATA ajeno | violación (`instruction_not_allowed:9`) |
| transferencia extra | transfer adicional hacia atacante | violación (`transfer_to_foreign_account`) |
| programa fuera de allowlist | instrucción a un program id desconocido | violación (`program_not_allowed`) |
| subentrega | saldo posterior bajo `minOut` | violación (`min_out_not_met`) |
| origen que no baja | saldo posterior del origen igual al previo | violación (`input_did_not_decrease`) |
| fee payer distinto | fee payer ≠ wallet atada | violación |
| simulación caída | `simulateTransaction` con `err` | violación (`simulation_failed`) |
| transacción ilegible | bytes que no son una tx | `POLICY_UNAVAILABLE` 503, no se permite |
| caso limpio | swap USDC→SOL canónico | `verdict:"ok"` |

Más: catálogo versionado (mismo `catalogVersion` ⇒ mismo contenido), resolución de lookup tables v0, y que **ninguna** ruta real quede habilitada (el listado de rutas reales no cambia).

## Riesgos

| Riesgo | Mitigación |
|---|---|
| Tx de Jupiter con efectos fuera de `minOut` (#36) | política completa + tests negativos por clase |
| Token falso (mint spoofing) | catálogo por mint exacto, sin búsqueda por símbolo |
| Price impact alto | umbral existente del 3 % en `CreateQuote` |
| MEV/slippage | `SLIPPAGE_BPS` configurable por ambiente |
| Salida en SOL (envuelve a WSOL en una cuenta del usuario) | hoy tocaría tres cuentas del usuario y la política la rechaza; la venta real sigue en `REAL_SELL_UNSUPPORTED`, y habilitarla exige reconocer el ATA de WSOL |
| Degradar a "sin política" | `POLICY_UNAVAILABLE` es falla cerrada, nunca permiso |

## Vista previa de la política (v0.21.0)

`POST /api/v1/swaps/policy-preview` (detrás de `FEATURE_SWAPS_GENERIC`) cotiza en
mainnet con Jupiter, corre **la misma** política sobre la transacción y devuelve el
veredicto. No crea confirmación, no guarda quote, no firma y no envía: la respuesta
trae `verdict`, `reasons`, `programs`, `deltas` de saldo, `minOutAtomic` y un `notice`
que lo dice explícitamente. Es la única forma de ver la política juzgar una
transacción viva mientras el despliegue corre en devnet, donde Jupiter no cotiza.

- Requiere una wallet atada con prueba de posesión; sin ella responde `WALLET_REQUIRED`.
- `POLICY_PREVIEW_RPC_URL` elige el clúster de mainnet; un host devnet o un esquema que
  no sea https responde `POLICY_PREVIEW_DISABLED` 503 en vez de simular en la red
  equivocada.
- Sin wallet ni transacción en la respuesta: lo único que sale es la decisión.
- Rate limit por usuario (`10/min`) porque cada llamada consume una quote de Jupiter y
  una simulación del cluster.
- Una violación es una respuesta válida (200 con `verdict:"violation"`), no un error:
  el objetivo es ver por qué se rechaza.
