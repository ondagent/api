# 13 — Cuentas, sesiones y límite provisional (E1)

Contrato C0 · **E1 servida en v0.15.0** (rutas `stable` en el contrato). Lo que cambia la superficie de la cuenta está detrás de `FEATURE_ACCOUNT_V2` (`false` por default); `/me/limits`, `/me/export` y `/server-info` están siempre disponibles. Sin dinero real: la cuenta no mueve fondos, pero habilita transferencias, swaps y copy, así que comparte las reglas duras del bloque (`EXECUTION_ENABLED=false`, `EXECUTION_NETWORK=devnet`).

## Objetivo

Cerrar el ciclo de vida de la cuenta —verificar email, recuperar contraseña, handle, sesiones revocables, exportación y borrado, MFA TOTP opcional, rate limit de login por cuenta+IP, sin enumeración de usuarios— y publicar el **límite provisional compartido** que usan transferencias, swaps y propuestas de copy.

## Alcance

- Tokens de un solo uso hasheados (email y reset) con TTL y reuso bloqueado.
- Handle único y perfil mínimo (base del social de la etapa E5).
- Sesiones listables y revocables; logout de una o de todas.
- Exportación de datos (JSON) y borrado de cuenta con anonimización.
- MFA TOTP opcional (RFC 6238, 6 dígitos, 30 s, ventana ±1).
- Rate limit de login por **cuenta + IP**, además del límite por IP que ya existe.
- `GET /api/v1/me/limits` y `GET /api/v1/server-info`.

## Fuera de alcance

- Envío real de email (Infra, AGEN-7): el receptor sintético de prueba se inyecta con `Config.DeliverAccountEmail`. Sin receptor, el servidor no emite tokens de email. Nunca se registran tokens, enlaces ni semillas TOTP en logs.
- KYC/AML, H11, custodia: siguen siendo decisiones de Dino antes de abrir al público.
- Cambio de email (queda para una etapa posterior; el esquema lo permite).

## Límite provisional (Anexo B.1) — requisito de terminado

Texto exacto, en la constante `LIMIT_NOTICE` de `config.go`, en la respuesta de la API, en `.env.example` y en esta spec:

> **«límite provisional de USD 15, revisar antes de abrir al público»**

- **Un solo contador diario por usuario**, compartido por transferencias salientes, swaps y propuestas de copy-trading. **No** cuentan las recepciones de depósito ni el faucet.
- `USER_DAILY_LIMIT_USD` (default **15**). `PER_ORDER_LIMIT_USD` es **derivado** en código (`PerOrderLimitUSD = DailyLimitUSD`) mientras no se separen: una sola variable, un solo valor. Las variables históricas `EXECUTION_PER_PROPOSAL_CAP_USD`/`EXECUTION_DAILY_CAP_USD` (25/50) quedan deprecadas: si llegan seteadas, se ignoran con warning y el valor vigente es el nuevo.
- **Ventana:** día calendario **UTC** (00:00:00–23:59:59.999Z). El reset es determinista, no depende del reloj del cliente ni de DST. `/me/limits` devuelve `window.resetsAt` para que la UI muestre la hora de reposición.
- **Agregación por usuario, nunca por wallet:** un usuario con dos wallets vinculadas sigue teniendo un contador. El test falla si el consumo se aísla por `wallet_id`.
- **Reserva y consumo:** el cupo se *reserva* cuando la operación pasa el gate (transferencia creada, swap cotizado, propuesta de copy emitida) y pasa a *consumido* cuando queda `executed`. Se **libera** si la operación se rechaza, vence o falla antes de enviar. Nunca se libera después de enviar una transacción (estado incierto ≠ fallo).
- **Quién reserva, exactamente:** un swap reserva al crear su confirmation, con el `id` de la confirmation como referencia —igual que una transferencia—, por el monto en USD de la pata USDC de su quote; una propuesta de copy llega con la reserva ya hecha por la propuesta y no vuelve a reservar, y un aporte de plan no reserva. `reconcileSwapReservations` consume las reservas de swaps cuya confirmation terminó `executed` y libera las de las que terminaron `rejected`, `expired`, `superseded` o `failed`; es idempotente y corre en el sweeper, al rechazar y al crear una confirmation nueva, así que un cupo nunca queda tomado por un swap que ya no existe aunque el proceso muera entre las dos escrituras.

```mermaid
stateDiagram-v2
    [*] --> reserved: gate abierto (transfer / swap / copy)
    reserved --> consumed: executed
    reserved --> released: rejected | expired | failed_pre_send
    consumed --> consumed: nunca vuelve
    note right of reserved: suma en usedTodayUsd
    note right of released: no suma
```

### `GET /api/v1/me/limits` (`session`)

```json
{
  "dailyUsd": 15,
  "perOrderUsd": 15,
  "usedTodayUsd": 3.5,
  "usedByKind": { "transfer": 2, "swap": 1.5, "copyProposal": 0 },
  "remainingTodayUsd": 11.5,
  "provisional": true,
  "notice": "límite provisional de USD 15, revisar antes de abrir al público",
  "window": { "kind": "calendar_day_utc", "startsAt": "2026-12-01T00:00:00.000Z", "resetsAt": "2026-12-02T00:00:00.000Z" },
  "currency": "USD"
}
```

Reglas del campo: `provisional` es `true` mientras el límite no esté revisado para abrir al público; `notice` lleva el texto exacto. Un test falla si `provisional` deja de ser `true` sin que el límite se haya revisado, si falta `notice`, si `perOrderUsd != dailyUsd` con la derivación vigente, o si el texto difiere del literal.

### `GET /api/v1/server-info` (`public`)

Para el badge PAPER/DEVNET de la UI:

```json
{ "mode": "paper", "network": "devnet", "executionEnabled": false, "usdcMint": "4zMMC9srt5Ri5X14GAgXhaHii3GnPAEERYPJgZJDncDU",
  "flags": { "accountV2": false, "walletEmbedded": false, "transfers": false, "swapsGeneric": false, "social": false },
  "provisionalLimit": { "dailyUsd": 15, "notice": "límite provisional de USD 15, revisar antes de abrir al público" } }
```

`mode` sale de `EXECUTION_ENABLED` (`paper` cuando está en `false`), `network` de `EXECUTION_NETWORK`, y `executionEnabled` se publica para que la UI pueda mostrarlo sin adivinar. Nunca expone secretos ni URLs de RPC con credenciales.

## Errores nuevos

| Código | HTTP | Cuándo |
|---|---|---|
| `LIMIT_EXCEEDED` | 422 | la operación supera el saldo diario o por orden. `details: {dailyUsd, perOrderUsd, usedTodayUsd, resetsAt, notice}`; el `message` **incluye la nota** |
| `EMAIL_NOT_VERIFIED` | 403 | la cuenta no verificó el email y la ruta lo exige |
| `TOKEN_INVALID` | 422 | token de un solo uso inexistente, vencido o ya usado (mismo código para los tres: no filtra estado) |
| `MFA_REQUIRED` | 401 | la cuenta tiene TOTP activo y el login no trajo código |
| `MFA_INVALID` | 401 | código TOTP incorrecto (mismo envelope que credenciales inválidas) |
| `HANDLE_TAKEN` | 409 | handle ya reservado |
| `HANDLE_INVALID` | 422 | handle fuera de `^[a-z0-9_]{3,20}$` o reservado |
| `SESSION_NOT_FOUND` | 404 | revocar una sesión que no es del usuario (404, nunca 403) |

Envelope: `{"error":{"code","message","details"?}}` (el existente).

## Contratos

| Método | Ruta | Guarda | Flag | Notas |
|---|---|---|---|---|
| POST | `/api/v1/auth/verify-email` | public | FEATURE_ACCOUNT_V2 | `{token}` → 200 `{verified:true, handle?}`; token de un solo uso |
| POST | `/api/v1/auth/resend-verification` | session | FEATURE_ACCOUNT_V2 | cooldown 60 s; siempre 202, exista o no pendiente |
| POST | `/api/v1/auth/password/forgot` | public | FEATURE_ACCOUNT_V2 | `{email}` → `200 {ok:true}` uniforme para email existente o inexistente, salvo rate limit por IP |
| POST | `/api/v1/auth/password/reset` | public | FEATURE_ACCOUNT_V2 | `{token, password}` → 200; revoca **todas** las sesiones |
| POST | `/api/v1/auth/mfa/totp` | session | FEATURE_ACCOUNT_V2 | `{action:"enroll"|"activate", password?, code?}`; `enroll` exige la contraseña actual y devuelve `otpauthUrl` y secreto una sola vez |
| DELETE | `/api/v1/auth/mfa/totp` | session | FEATURE_ACCOUNT_V2 | exige `x-mfa-code`; desactiva MFA y revoca las otras sesiones |
| GET | `/api/v1/settings/sessions` | session | FEATURE_ACCOUNT_V2 | lista con `id, createdAt, expiresAt, ip?, userAgent?, current:bool` |
| DELETE | `/api/v1/settings/sessions/{id}` | session | FEATURE_ACCOUNT_V2 | 404 si no es propia; 200 `{revoked:true}` |
| PATCH | `/api/v1/me` | session | FEATURE_ACCOUNT_V2 | `{handle}` → 200; `HANDLE_TAKEN`/`HANDLE_INVALID` |
| GET | `/api/v1/me/export` | session | — | JSON completo del usuario (cuenta, wallets, ledger, confirmaciones, social), `content-disposition: attachment` |
| DELETE | `/api/v1/me` | session | FEATURE_ACCOUNT_V2 | `{password, confirm:"BORRAR", mfaCode?}`; exige TOTP si está activo; anonimiza PII, conserva el audit log y el ledger contable, invalida sesiones y tokens |

## Modelo de datos (migración `0004_account.sql`)

Aditiva; cada sentencia es un `ALTER TABLE ... ADD COLUMN` o un `CREATE TABLE` nuevo, sin `DROP` ni `UPDATE` de datos existentes.

- `users`: `email_verified_at TEXT`, `handle TEXT`, `handle_normalized TEXT`, `mfa_secret TEXT`, `mfa_activated_at TEXT`, `deleted_at TEXT`. Índice único parcial `users_handle_unique ON users(handle_normalized) WHERE deleted_at IS NULL`.
- `auth_tokens(id, user_id, kind, token_hash UNIQUE, expires_at, used_at, created_at)` con `kind in ('email_verify','password_reset','mfa_challenge')`.
- `login_attempts(user_key, ip, attempted_at, ok)` + índice `(user_key, attempted_at)` para el rate limit cuenta+IP.
- `daily_limit_usage(id, user_id, kind, amount_usd DOUBLE PRECISION, state, ref_id, day_utc TEXT, created_at)`, `kind in ('transfer','swap','copy_proposal')`, `state in ('reserved','consumed','released')`, `UNIQUE(user_id, ref_id)`, índice `(user_id, day_utc)`.

Equivalente SQLite en `initSchema` (mismas tablas/columnas; `ALTER` con guarda `tableCols`, y las tablas nuevas dentro del predicado de corte para que una base existente las cree en el primer boot).

**Reversión:** detener escritores, respaldar la base y ejecutar `0004_account.down.sql` en PostgreSQL con `ON_ERROR_STOP=1`; la transacción revierte objetos y el registro de migración a 0003. En SQLite, con los escritores detenidos y una copia verificada, ejecutar en una transacción `DROP INDEX users_handle_unique`, `DROP TABLE` de `auth_tokens`, `login_attempts` y `daily_limit_usage`, y `ALTER TABLE users DROP COLUMN` para cada una de las seis columnas E1 listadas arriba. La reversión elimina metadatos E1 y no deshace borrados de cuenta ni cambios de contraseña. No habilitar el binario anterior antes de verificar el esquema.

## Pruebas (familia `contract_test.go`)

1. Registro → verificar → login → reset → logout, con tokens de un solo uso y reuso rechazado.
2. `password/forgot` responde 200 idéntico para email existente e inexistente (comparación byte a byte del cuerpo y del status; sin diferencia de código).
3. Rate limit de login: N intentos fallidos por cuenta+IP → 429; los mismos intentos desde otra IP arrancan su propio cubo.
4. Revocación de sesión: la sesión revocada deja de autenticar; revocar la sesión de otro usuario da 404.
5. Borrado: la cuenta deja de loguear, el audit log se conserva, el handle queda liberado.
6. Límite: transferencia + swap + propuesta de copy suman **el mismo** contador; con dos wallets vinculadas el consumo no se duplica ni se separa; `provisional` sigue `true`; `notice` byte-exacto en la respuesta y en el error `LIMIT_EXCEEDED`.
7. Exportación: JSON válido, sin `password_hash` ni secretos TOTP.

## Riesgos

| Riesgo | Mitigación |
|---|---|
| Enumeración de usuarios | 200 uniforme para recuperación, `TOKEN_INVALID` uniforme y verificación Argon2id también para cuentas inexistentes |
| Takeover por reset | token hasheado de un solo uso, TTL 30 min, revoca todas las sesiones, sin autologin tras reset |
| Spam de emails | cooldown por cuenta+IP y tope diario por email |
| Migrar usuarios existentes | `email_verified_at NULL`; solo las features nuevas exigen verificación |
| Rate limit en memoria (multi-réplica) | el contador de intentos vive en la base (`login_attempts`), no en el mapa por proceso |
