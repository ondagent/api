# Compra tokenizada con firma en la wallet del usuario (v0.14.0)

Especifica el camino de compra real de Onda: la clave nunca sale de la wallet del
usuario, Onda arma la orden y el usuario la aprueba. Complementa
[02-swaps-xstocks.md](02-swaps-xstocks.md) y [04-confirmation-gate.md](04-confirmation-gate.md).

## Alcance

| Pieza | Qué hace |
|---|---|
| Catálogo | Allowlist cerrada: USDC + SPYx, AAPLx, NVDAx (`registry.go`). Sin override por env. |
| Red | `EXECUTION_NETWORK` = `mainnet` (default) o `devnet`. Jupiter solo sirve mainnet: en devnet el server no cotiza swaps. |
| Modo | `EXECUTION_ENABLED=true` → `mode: "real"`. En `false` todo sigue siendo paper, igual que antes. |
| Operación | Solo **compra** desde USDC. La venta real con firma todavía no está habilitada (`REAL_SELL_UNSUPPORTED`). |
| Topes | 25 USD por orden (`EXECUTION_PER_PROPOSAL_CAP_USD`) y 50 USD por día (`EXECUTION_DAILY_CAP_USD`), contados sobre confirmaciones reales ejecutadas. |
| Custodia | El token aterriza directo en la wallet del usuario. No existe retiro desde el servidor ni wallet del servidor en el camino real. |
| Clave privada | Nunca entra al backend. Lo único que el servidor acepta es una transacción con el slot de firma ya lleno, y la verifica. |
| Elegibilidad | **Declarada, no verificada.** `eligibility: {status: "declared", verified: false}` en `/api/v1/assets` y en las tools MCP. Dino asume la elegibilidad (Argentina/xStocks). No hay enforcement de jurisdicción porque no hay determinación registrada; cuando exista, se aplica en tiempo de quote. |

## Flujo

```mermaid
sequenceDiagram
    participant W as Web (Phantom)
    participant A as API
    participant J as Jupiter
    participant S as Solana RPC
    W->>A: POST /api/v1/wallets/connected {address}
    W->>A: POST /api/v1/chat/message {message, walletAddress}
    A->>S: getBalance + getTokenAccountsByOwner (USDC del taker)
    A->>J: /swap/v2/order?taker=<address>
    J-->>A: tx + minOut + signatureFee/prioritizationFee
    A-->>W: confirmation {mode:"real", walletAddress, gas}
    W->>A: POST /confirmations/:id/present
    W->>A: POST /confirmations/:id/confirm
    A->>S: getBalance (SOL para gas)
    A-->>W: awaiting_signature {transactionB64, gas, expiresAt}
    W->>W: Phantom firma (signTransaction)
    W->>A: POST /confirmations/:id/submit {signedTransaction}
    A->>A: verifica mensaje idéntico + fee payer + firma ed25519
    A->>S: sendTransaction
    A->>S: getTransaction (finalized)
    A->>A: reconcilia actualOut >= minOut
    A-->>W: receipt {signature, explorerUrl, actualOut, saldo}
```

1. **Atar la wallet.** `POST /api/v1/wallets/connected {address, network}` crea o
   reutiliza una fila de `wallets` con `provider="phantom-connect"`,
   `mode="connected"` y la dirección pública. Sin wallet atada, con ejecución
   encendida, la quote falla con `WALLET_REQUIRED` y la confirmation no se puede
   crear.
2. **Cotizar para el usuario.** El quote llama a Jupiter con `taker` = la
   dirección conectada, verifica que el saldo USDC on-chain alcance y persiste el
   desglose de fees que devolvió Jupiter (`signatureFeeLamports`,
   `prioritizationFeeLamports`, `rentFeeLamports`, payer) en la quote.
3. **Confirmar no envía.** `confirm` registra la decisión, crea la orden con
   `signature_intent` vacío, comprueba que haya SOL para el gas y devuelve la
   transacción de Jupiter en base64. Estado de la confirmation: `confirmed`.
   Si falta SOL: `422 INSUFFICIENT_SOL_FOR_GAS` con el monto faltante y la
   dirección a fondear. Nada se envió.
4. **Firmar en Phantom.** El cliente deserializa la transacción, la firma con
   Phantom Connect y devuelve los bytes firmados.
5. **Verificar antes de enviar.** El servidor compara los bytes del mensaje con
   los de la quote (una transacción distinta se rechaza con
   `SIGNED_TRANSACTION_MISMATCH`), exige que el fee payer sea la wallet atada y
   valida la firma Ed25519 (`SIGNED_TRANSACTION_INVALID`). Una firma vacía es
   `SIGNED_TRANSACTION_UNSIGNED`.
6. **Enviar y esperar.** La signature se persiste **antes** de llamar al RPC;
   después `sendTransaction` y `getTransaction` hasta `finalized` (ventana
   `EXECUTION_WAIT_MS`). Si la finalidad no se observa, la confirmation queda
   `executing` con su firma y un reconciliador la resuelve por signature; nunca
   se reenvía.
7. **Reconciliar.** `actualOutAtomic` se calcula con los saldos del token de
   salida del dueño en `preTokenBalances`/`postTokenBalances`. Si
   `actualOutAtomic < minOutAtomic` la confirmación falla con `MIN_OUT_NOT_MET`,
   conserva la signature y no se reporta como éxito.
8. **Comprobante.** `receipt` con signature, `explorerUrl` (solscan en mainnet,
   explorer con `?cluster=devnet` en devnet), slot, fee, monto ejecutado y saldo
   resultante del token.

## Idempotencia

- La decisión tiene como clave `confirmationId`: un segundo `confirm` devuelve el
  estado actual sin re-ejecutar.
- El envío tiene como clave la **signature persistida** en `orders.signature_intent`.
  Un `submit` repetido, un reintento de red o el reconciliador buscan la firma
  on-chain y nunca generan un segundo envío. Si la firma no aparece finalizada,
  la confirmation falla a la vista del usuario con un link al explorer.
- La cadena de auditoría (`audit_log`) registra `wallet_connected`,
  `signing_required`, `signature_received`, `executed` o `failed` con sus
  payloads, y sigue verificando con `VerifyAuditChain`.

## Ensayo en devnet

`backend-go/cmd/devnet-rehearsal` ejercita el lado del servidor: arma una
transferencia de 0,001 SOL, la firma con una clave de prueba local (sustituto del
prompt de Phantom), la envía con el mismo cliente que producción, espera
`finalized` y reconcilia los deltas de saldo. Solo emite recibo si ambos deltas
coinciden; si no observa finalidad, imprime la signature para consultarla y no
reenvía.

Probado: formato de wire, envío, finalidad, cálculo de fee, reconciliación de
saldos y recibo con link devnet. **No** probado por ese ensayo: la ruta de
Jupiter (no existe en devnet), el prompt de Phantom, un swap de xStock, la
reconciliación de tokens contra un swap real, ni la UI.

## Configuración

| Variable | Default | Uso |
|---|---|---|
| `EXECUTION_ENABLED` | `false` | Enciende el camino real. Se lee del entorno; `ONDA_ENV=staging` la rechaza al arrancar y nadie más la cambia en caliente. |
| `EXECUTION_NETWORK` | `devnet` | Fijada en config, no en el entorno: Jupiter solo cotiza mainnet, así que la compra real exige su propio cambio de código. |
| `USER_DAILY_LIMIT_USD` | `15` | Tope provisional compartido; el tope por orden se deriva de él. Las variables `EXECUTION_*_CAP_USD` quedaron deprecadas e ignoradas. |
| `POLICY_PREVIEW_RPC_URL` | `https://api.mainnet-beta.solana.com` | Clúster de la vista previa de política (spec 11): solo cotiza y simula. |
| `EXECUTION_WAIT_MS` | `15000` | Ventana de espera de finalidad en `submit`. |

## Pendientes conocidos

- Elegibilidad: no hay verificación ni enforcement; el estado es declarado.
- Sólo compras: vender con firma de wallet requiere su propio diseño de aprobación.
- El primer ensayo con fondos reales sigue necesitando una wallet dedicada con
  USDC y SOL, y la autorización de Dino; este cambio no mueve fondos ni despliega.
