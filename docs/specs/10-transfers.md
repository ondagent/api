# 10 — Recibir y transferir (E3)

Contrato C0 · estado **stable** desde v0.17.0. Detrás de `FEATURE_TRANSFERS` (`false` por default). Solo devnet/paper: `EXECUTION_ENABLED=false` y `EXECUTION_NETWORK=devnet` forzado por config. Onda **nunca** guarda claves ni seeds.

## Estado en v0.17.0

Servido con el flag prendido: `GET /wallets/{id}/receive`, `GET /wallets/{id}/deposits`, la libreta de direcciones completa, `POST /transfers` y `GET /transfers/{id}`. La transferencia entra por el gate existente como `kind:"transfer"`; con `EXECUTION_ENABLED=false` el modo vivo es paper, donde la confirmación queda registrada y el monto cuenta contra el tope diario sin mover nada on-chain. El camino firmado (armar la transferencia SOL o SPL, guardarla verbatim, verificar los bytes firmados, persistir la firma antes de enviar y reconciliar en vez de reenviar) está implementado y se ejercita sólo con `EXECUTION_ENABLED` encendido contra devnet.

## Objetivo

Que un usuario pueda recibir SOL/USDC en su wallet vinculada y enviar fondos a otra dirección **pasando por el gate de confirmación existente**, sin autoenvío y sin poder reenviar una transacción de estado incierto.

## Alcance

- Recibir: dirección, QR, red, memo, guía de depósito y **faucet visible solo en devnet**.
- Detección de depósitos de **solo lectura** por wallet vinculada (`getSignaturesForAddress` + `getTransaction`), sin escribir on-chain.
- Transferir SOL y USDC (SPL) como confirmation `kind:"transfer"` sobre `present → confirm → submit`.
- Libreta de direcciones y **enfriamiento de destinos nuevos**.
- Topes: el contador provisional compartido de la spec 13 (USD 15/día y por orden) más un tope técnico por transferencia.
- Idempotencia por `transferId`; **nunca reenviar tras estado incierto**.

## Fuera de alcance

- Retiros desde el servidor, custodia de claves, transferencias mainnet, rampa ARS→USDC (etapa posterior, Ripio), pagos por lote.
- Mints fuera de la allowlist (`SOL` nativo y `USDC` del clúster configurado). Otros SPL tokens quedan para cuando el catálogo de E4 los apruebe.

## Recibir — guía de depósito y faucet (Anexo B.3)

`GET /api/v1/wallets/{id}/receive` (`session`, `FEATURE_TRANSFERS`):

```json
{
  "walletId": "w_01",
  "address": "9xQeWvG816bUx9EPa2r5yY8o1uYb2qVYV6cR7oQx4ZsA",
  "network": "devnet",
  "mints": [{ "symbol": "SOL", "mint": "So11111111111111111111111111111111111111112", "decimals": 9 },
            { "symbol": "USDC", "mint": "4zMMC9srt5Ri5X14GAgXhaHii3GnPAEERYPJgZJDncDU", "decimals": 6 }],
  "memo": null,
  "guide": {
    "title": "Enviá solo SOL o USDC de la red devnet",
    "steps": ["Abrí la wallet de origen y elegí el mismo activo.", "Verificá que la red sea devnet: otra red pierde los fondos.", "Copiá la dirección o escaneá el QR y enviá."],
    "warning": "Los fondos de otra red (mainnet) no llegan a esta wallet y no se pueden recuperar desde Onda."
  },
  "faucet": {
    "available": true,
    "instructions": "El RPC público de Solana no da airdrops: pedí SOL devnet en faucet.solana.com con tu dirección y USDC de prueba por el procedimiento manual de docs/specs/10-transfers.md#faucet-devnet.",
    "url": null
  }
}
```

- `faucet` se incluye **solo** cuando `EXECUTION_NETWORK=devnet`; en cualquier otra red viene `null` (campo presente, valor nulo).
- `url` viene de `DEVNET_FAUCET_URL` (Infra decide qué faucet; si no está seteada, `null` y la guía queda como texto).

### Procedimiento manual de faucet (devnet)

El RPC público `api.devnet.solana.com` **no entrega airdrops**. En devnet el fondeo es manual y documentado:

1. Tomar la dirección de `GET /api/v1/wallets/{id}/receive`.
2. SOL para gas: pedir en <https://faucet.solana.com>.
3. USDC de prueba: solicitar al operador una transferencia desde una wallet devnet ya fondeada con el mint de prueba indicado en `/receive`. El destino es la dirección **pública** del usuario; el servidor no firma nada.
4. Verificar con `GET /api/v1/wallets/{id}/deposits?since=<iso>` que el depósito aparece.

## Transferir

`POST /api/v1/transfers` (`session`, `FEATURE_TRANSFERS`):

```json
{ "walletId": "w_01", "mint": "USDC", "amountAtomic": "2500000", "to": "7xKXtg2CW87d97TXJSDpbD5jBkheTqA83TZRuJosgAsU",
  "transferId": "uuid-v4-del-cliente", "memo": null, "addressBookId": null }
```

Respuesta: la confirmation del gate, con `kind:"transfer"` y los campos de siempre.

```json
{ "id": "c_01", "kind": "transfer", "status": "pending_confirmation", "mode": "paper", "network": "devnet",
  "walletId": "w_01", "to": "7xKXtg2CW87d97TXJSDpbD5jBkheTqA83TZRuJosgAsU", "toLabel": null, "mint": "USDC", "amountAtomic": "2500000", "amountUsd": 2.5,
  "fee": { "lamports": 5000, "sol": 0.000005, "payer": "9xQe…4ZsA" },
  "destination": { "known": false, "coolingDown": false, "availableAt": null },
  "limits": { "dailyUsd": 15, "usedTodayUsd": 2.5, "remainingTodayUsd": 12.5, "notice": "límite provisional de USD 15, revisar antes de abrir al público" },
  "expiresAt": "2026-12-01T15:45:00.000Z" }
```

Después siguen los endpoints del gate que ya existen: `POST /confirmations/{id}/present`, `/confirm`, `/submit` (`{signedTransaction}`), `/reject`.

### Reglas de la transferencia

| Regla | Comportamiento |
|---|---|
| Allowlist de mints | solo `SOL` nativo y `USDC` de `EXECUTION_NETWORK`. Otro mint → `MINT_NOT_ALLOWED` 422 |
| Destino válido | base58 de 32 bytes, no la propia wallet, no una PDA/programa conocida, no la wallet del sistema → `DESTINATION_NOT_ALLOWED` 422 |
| Destino nuevo | no está en la libreta: **enfriamiento 24 h**. En devnet el enfriamiento está en `0` (documentado y auditable) porque no hay dinero en riesgo; en cualquier otra red es 24 h y el gate exige doble confirmación → `DESTINATION_COOLING_DOWN` 409 con `availableAt`. El destino se considera conocido al confirmar la primera transferencia exitosa a él |
| Tope | `dailyUsd` y `perOrderUsd` del contador compartido (spec 13) → `LIMIT_EXCEEDED` |
| Gas | si faltan lamports para la fee → `INSUFFICIENT_SOL_FOR_GAS` (código existente) |
| Idempotencia | `transferId` es del cliente: repetir el POST con el mismo `transferId` devuelve la **misma** confirmation, nunca crea otra |
| Una vez | el envío se reclama con un `UPDATE ... WHERE signature_intent IS NULL`; la firma se persiste **antes** de enviar |
| Estado incierto | si el envío no confirma en `EXECUTION_WAIT_MS`, la respuesta es `status:"executing"` con `receipt.signature`; el reconciliador la resuelve consultando la cadena. **Nunca** se reenvía |
| Fee payer | la wallet del usuario; se verifica que el mensaje firmado sea idéntico al armado (misma verificación de bytes de `chain.go`) |

Valoración en USD: USDC = 1.00 exacto (peg), SOL = precio Jupiter `price/v3` de solo lectura. Si el precio no está disponible → `PRICE_UNAVAILABLE` 503 y **no se crea la transferencia** (no hay precio de respaldo inventado).

En paper, `/confirm` verifica el saldo del activo en el ledger de la wallet de origen. A diferencia del flujo anterior, que aceptaba envíos sin fondeo, si el saldo no alcanza devuelve `422 INSUFFICIENT_PAPER_BALANCE`, no crea asientos y libera la reserva del tope diario. Si se ejecuta, debita el monto exacto del origen y acredita el mismo monto solo cuando el destino es otra wallet vinculada; para un destino externo registra únicamente el débito. El resultado y los asientos se guardan juntos, sin movimientos on-chain ni débitos duplicados al reintentar.

## Recibir depósitos (solo lectura)

`GET /api/v1/wallets/{id}/deposits?since=<iso>&limit=50` (`session`):

```json
{ "items": [{ "signature": "5j7s…", "mint": "USDC", "amountAtomic": "1000000", "amountUsd": 1,
              "slot": 312345678, "blockTime": "2026-12-01T14:02:11.000Z", "explorerUrl": "https://explorer.solana.com/tx/<signature>?cluster=devnet" }],
  "network": "devnet", "scannedUntil": "2026-12-01T15:40:00.000Z" }
```

- Firmas que **no** son depósitos (egresos, transfers salientes propios) se excluyen del listado.
- El servidor cachea el último slot escaneado por wallet (máx. 20 firmas por llamada) y responde `[]` con `scannedUntil` si no hubo movimiento: nunca escribe en la cadena.
- Rate limit por wallet: 6 consultas por minuto → `RATE_LIMITED`.

## Libreta de direcciones

| Método | Ruta | Cuerpo / parámetros |
|---|---|---|
| GET | `/api/v1/address-book` | `{items:[{id,address,label,network,createdAt,lastUsedAt}]}` |
| POST | `/api/v1/address-book` | `{address,label}` → 201; duplicado del mismo usuario → 409 `ADDRESS_ALREADY_SAVED` |
| DELETE | `/api/v1/address-book/{id}` | 404 si no es propia |

Guardar en la libreta **no** saltea el enfriamiento: la primera transferencia a una entrada recién guardada sigue siendo a un destino nuevo.

## Errores nuevos

`MINT_NOT_ALLOWED` 422 · `DESTINATION_NOT_ALLOWED` 422 · `DESTINATION_COOLING_DOWN` 409 · `LIMIT_EXCEEDED` 422 (con `notice`) · `PRICE_UNAVAILABLE` 503 · `TRANSFER_NOT_FOUND` 404 · `ADDRESS_ALREADY_SAVED` 409 · `INSUFFICIENT_SOL_FOR_GAS` 422 (existente) · `SIGNED_TRANSACTION_MISMATCH` 409 (existente).

## Modelo de datos (migración `0006_transfers.sql`)

- `address_book(id, user_id, address, label, network, created_at, last_used_at)`, `UNIQUE(user_id, address, network)`.
- `transfers(id, confirmation_id UNIQUE, user_id, wallet_id, mint, amount_atomic, amount_usd DOUBLE PRECISION, to_address, to_known BOOL, signature_intent, state, error_code, created_at)`, `UNIQUE(user_id, client_transfer_id)`.
- `deposit_events(id, wallet_id, signature, mint, amount_atomic, slot BIGINT, block_time TEXT, seen_at TEXT)`, `UNIQUE(wallet_id, signature, mint)`.
- `confirmations.kind TEXT DEFAULT 'swap'` (aditiva: `ADD COLUMN` con default, filas viejas quedan como `swap`).

## Pruebas

Espejo de `signed_execution_test.go`: tx alterada, sin firma, doble envío (segundo POST de `/submit` reconcilia y no reenvía), subentrega, `executing` reconciliado, fee payer distinto, destino propio, destino programa, mint fuera de allowlist, enfriamiento, `transferId` repetido, límite compartido con swap y copy, detección de depósitos que excluye egresos. Todo con fixtures offline; el devnet real solo por `cmd/devnet-rehearsal`.

## Riesgos

| Riesgo | Mitigación |
|---|---|
| Dirección envenenada (address poisoning) | libreta con etiqueta, enfriamiento, prefijo/sufijo visible en el gate, nunca truncar sin mostrar caracteres del medio |
| Doble envío | firma persistida antes del envío + reconciliador |
| Tx con instrucciones extra | `VerifySignedTransaction` compara los bytes del mensaje completo |
| Fuga por IDOR | todo `{id}` se resuelve con `user_id` en el WHERE; 404 uniforme |
