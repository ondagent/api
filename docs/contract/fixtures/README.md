# Fixtures del contrato C0 (unstable)

Ejemplos JSON de cada respuesta del contrato E1–E5, para que `ondagent/web` (AGEN-5) pueda construir y testear contra una forma estable mientras el servidor se implementa detrás de `FEATURE_*`.

- **No son datos reales ni semillas**: direcciones y montos son inventados, sin claves, sin tokens.
- Cada archivo agrupa una etapa y nombra claves con la forma `METHOD /path` o `error CODE`. Las claves no son rutas de API: son etiquetas del ejemplo.
- Si un fixture y una spec difieren, **manda la spec** y se corrige el fixture en el mismo PR.
- El literal del límite provisional aparece byte a byte en `me-limits.json`, `server-info.json`, `transfers.json` y `swap-policy.json`: «límite provisional de USD 15, revisar antes de abrir al público».

| Archivo | Etapa | Cubre |
|---|---|---|
| `server-info.json` | E1 | `GET /api/v1/server-info` (badge PAPER/DEVNET) |
| `me-limits.json` | E1 | `GET /api/v1/me/limits` (contador compartido, ventana UTC) |
| `accounts.json` | E1 | verificación, reset, sesiones, handle, borrado, MFA |
| `wallet-binding.json` | E2 | challenge, bind con prueba de posesión, desvincular, saldos |
| `transfers.json` | E3 | transferencia, gate, submit `executing`/finalizado, errores |
| `receive-deposits.json` | E3 | recibir (guía + faucet devnet), depósitos, libreta |
| `swap-policy.json` | E4 | catálogo, veredicto de política, errores |
| `social.json` | E5 | visibilidad, perfiles, amigos, copy propuestas |

## Preguntas de Producto (AGEN-5) y dónde están respondidas

1. **Ventana y reset del contador** → día calendario **UTC**; `GET /api/v1/me/limits.window` trae `startsAt`/`resetsAt` (spec 13).
2. **Cuándo reserva y consume una propuesta de copy** → reserva al emitirse, consume al ejecutarse, libera al rechazarse/vencer/fallar antes de enviar (spec 12 y spec 13).
3. **Valoración USD en devnet** → USDC = 1.00 fijo; SOL y demás por Jupiter `price/v3` de solo lectura; sin precio → `PRICE_UNAVAILABLE` 503 y la operación no se crea (specs 10–12).
4. **Segmento incierto** → nunca reintento ciego: `status:"executing"` con `receipt.signature` y reconciliación por firma (spec 10).
5. **Modo y red para el badge** → `GET /api/v1/server-info` con `mode`, `network`, `executionEnabled` (spec 13).
6. **Qué cuenta el límite** → solo transferencias salientes, swaps y propuestas de copy; recibir y faucet no cuentan (spec 13).
