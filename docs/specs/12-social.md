# 12 — Social paper y copy como propuestas (E5)

Contrato C0 · estado **unstable** hasta E5. Detrás de `FEATURE_SOCIAL` (`false` por default). **Solo paper**: nada de copy-trading real, ni exposición a terceros sin revisión legal (decisión de Dino, Anexo B).

## Objetivo

Perfil y handle públicos, amigos, visibilidad de cartera `private` por defecto, follows, y copy-trading **como propuestas** que el seguidor confirma por el mismo gate. Nunca autoejecución.

## Alcance

- Perfil con handle (de E1) y nombre visible.
- Amistades: solicitud, aceptación, rechazo, bloqueo.
- Visibilidad: `private | friends | public`, default **private**, con `hideAmounts` (porcentajes en vez de montos).
- Follows unidireccionales con perfil público.
- Copy: suscripción con tope en USD; cada operación del líder genera una **propuesta** en la cola del seguidor que pasa por el gate.
- 404 uniforme para ownership y para recursos invisibles; rate limit y reporte de abuso.

## Fuera de alcance

- Ejecución automática de copy (fuera del plan), leaderboards, feed público, mensajería, notificaciones push.
- Exponer la dirección on-chain de otro usuario: **no** se publica por defecto (permite rastrear fondos y doxxear).

## Modelo de privacidad

| Quién mira | private | friends | public |
|---|---|---|---|
| El dueño | completa | completa | completa |
| Amigo | 404 | completa (montos ocultos si `hideAmounts`) | ídem friends |
| Seguidor / desconocido | 404 | 404 | solo si `public` |
| Anónimo (sin sesión) | 404 | 404 | 404 (todas las rutas exigen sesión) |

La respuesta de portfolio ajeno es una **vista separada** (`GET /api/v1/users/{handle}/portfolio`), nunca el objeto propio con campos omitidos: así no hay forma de que un endpoint nuevo reutilice el serializer propio y filtre.

```json
{ "handle": "dino", "displayName": "Dino", "visibility": "friends", "relationship": "friend",
  "hideAmounts": true,
  "summary": { "totalUsd": null, "totalPct": 12.4, "positions": [{ "symbol": "SPYx", "weightPct": 62.1 }] },
  "asOf": "2026-12-01T15:00:00.000Z" }
```

Con `hideAmounts:true` los montos van en `null` **y** los campos de monto no existen en el JSON de posiciones (no alcanza con `null`).

## Endpoints

| Método | Ruta | Notas |
|---|---|---|
| GET | `/api/v1/me/visibility` | visibilidad propia vigente `{handle, portfolio, hideAmounts}`; sin handle responde el default efectivo (`private`, montos ocultos) en vez de error, para que el control se pinte antes del onboarding |
| PATCH | `/api/v1/me/visibility` | `{portfolio:"private"\|"friends"\|"public", hideAmounts:bool}` → 200 con el estado nuevo |
| GET | `/api/v1/friends` | amistades aceptadas del que llama: `items:[{userId, handle, displayName, since}]`, `total`; un bloqueo borra la arista, así que el bloqueado nunca aparece |
| GET | `/api/v1/friends/requests` | solicitudes **recibidas** pendientes: `items:[{id, userId, handle, displayName, createdAt}]`, `total`; las enviadas no se listan porque lo único que se puede hacer con ellas es esperar |
| POST | `/api/v1/friends/requests` | `{handle}`; repetir devuelve la solicitud vigente (idempotente); tope 20/día → `RATE_LIMITED` |
| POST | `/api/v1/friends/requests/{id}/accept` | solo el destinatario; 404 uniforme |
| POST | `/api/v1/friends/requests/{id}/decline` | ídem |
| DELETE | `/api/v1/friends/{userId}` | rompe amistad o bloquea/bloqueo |
| GET | `/api/v1/users/{handle}` | perfil; 404 si no existe, está bloqueado o es privado y no sos amigo |
| GET | `/api/v1/users/{handle}/portfolio` | vista separada según la matriz |
| POST / DELETE | `/api/v1/follows/{handle}` | seguir requiere perfil público |
| POST / DELETE | `/api/v1/blocks/{userId}` | rompe amistad, follows y copy en ambos sentidos; suma el caso «bloqueado» a la matriz |
| POST | `/api/v1/copy` | `{leaderHandle, capUsd}`; `capUsd <= USER_DAILY_LIMIT_USD` |
| DELETE | `/api/v1/copy/{leaderHandle}` | cancela; las propuestas pendientes se liberan |
| GET | `/api/v1/copy/proposals` | cola del seguidor: `items:[{id, confirmationId, leaderHandle, symbol, side, amountUsd, reservedUsd, expiresAt, state}]`, `total` |

## Copy: reserva, consumo y liberación

Cada operación del líder (paper) emite, para cada seguidor activo, una propuesta:

- La propuesta **reserva** cupo en el contador compartido (spec 13) por `min(amountUsd del líder, capUsd)`, y **la confirmation del seguidor se arma por ese mismo monto**: lo que se cobra es exactamente lo que el contador reservó. Antes de este ajuste la confirmation se armaba por el monto del líder y sólo se reservaba el tope, así que un `capUsd` menor que la operación del líder se podía exceder confirmando.
- Pasa a **consumido** cuando el seguidor la confirma y la operación queda `executed`.
- Se **libera** si el seguidor la rechaza, si vence (`GATE_TTL_MS`), si la suscripción se cancela o si el movimiento paper no llega a ejecutarse. Recibir depósitos y usar faucet no modifican el cupo.
- Una propuesta **nunca** se ejecuta sola: sin `confirm` del seguidor, vence y libera.
- Si el cupo no alcanza al momento de emitir, la propuesta no se crea y el seguidor recibe el evento `copy_proposal_skipped` con `reason:"limit"` (no bloquea al líder).

## La cola es un índice hacia el gate, no una orden

Ninguna propuesta lleva un verbo propio. `GET /api/v1/copy/proposals` entrega el `id` de la propuesta y el `confirmationId` del seguidor, y lo único accionable es el segundo: la propuesta se confirma o se rechaza por `POST /api/v1/confirmations/{confirmationId}/present|confirm|reject`, la misma puerta que cualquier otra operación paper. No hay `POST /api/v1/copy/proposals` porque una propuesta no es una orden: se convierte en una recién cuando el seguidor la confirma con su propia confirmation, y un segundo verbo que "aceptara" una propuesta sería una segunda ruta de ejecución que el gate no podría distinguir.

Un `confirmationId` ausente significa que la propuesta no está en condiciones de confirmarse; el cliente lo trata como tal en vez de inventar un id.

## Errores nuevos

`PROFILE_NOT_FOUND` 404 (idéntico para inexistente, privado o bloqueado) · `FOLLOW_REQUIRES_PUBLIC` 409 · `COPY_CAP_EXCEEDED` 422 · `COPY_NOT_ACTIVE` 404 · `LIMIT_EXCEEDED` 422 (con `notice`).

## Modelo de datos (migraciones `0009_social.sql` y `0010_blocks.sql`)

`profiles(user_id PK, handle_normalized UNIQUE, display_name, visibility TEXT DEFAULT 'private', hide_amounts INT DEFAULT 1, updated_at)` · `friend_edges(id, user_a, user_b, state, created_at)` con `CHECK(user_a < user_b)` · `follows(follower_id, leader_id, created_at)` · `copy_subscriptions(id, follower_id, leader_id, cap_usd DOUBLE PRECISION, state, created_at)` · `copy_proposals(id, subscription_id, leader_confirmation_id, follower_confirmation_id, reserved_usd DOUBLE PRECISION, state, created_at)`.

Aditiva: solo `CREATE TABLE`/`CREATE INDEX`. `hide_amounts` es `INTEGER` 0/1 en SQLite y `BOOLEAN` en PostgreSQL: se lee con `Row.Bool`, nunca con `Int(...) == 1`, porque la segunda forma devuelve `false` en PostgreSQL y esa rama muestra montos que el dueño pidió ocultar.

## Pruebas

Matriz de acceso dueño / amigo / seguidor-desconocido / anónimo / bloqueado × `private|friends|public` como test de tabla (20 casos). Copy: propuesta que **no** se ejecuta sin `confirm` (test explícito), liberación por rechazo/vencimiento/fallo, tope compartido con transfer y swap, y que la dirección on-chain ajena nunca aparece en ninguna respuesta social.

## Estado de la etapa

E5 se entrega en dos incrementos. El primero (mergeado como #18) sirve perfiles, visibilidad, amistades, follows y la vista de cartera ajena, con la matriz de acceso como test y la migración `0009_social`. El segundo (#19) agrega el bloqueo `POST/DELETE /api/v1/blocks/{userId}` con su migración `0010_blocks` y el copy como propuestas. El segundo incremento sirve `POST/DELETE /api/v1/copy`, la cola de propuestas y el bloqueo. Cada propuesta se convierte en una confirmation paper del seguidor con su quote y su reserva; solo puede haber una propuesta viva por seguidor, y una operación nueva libera la anterior en vez de apilar reservas.

## Riesgos

| Riesgo | Mitigación |
|---|---|
| Fuga de cartera (IDOR, caché, enumeración por handle) | vista separada, default private, 404 uniforme, `cache-control: no-store` en vistas ajenas |
| Doxxing vía dirección on-chain | la dirección no se publica; el portfolio ajeno es solo símbolo + peso/monto agregado |
| Manipulación del copy (líder ilíquido) | solo propuestas con confirmación individual, catálogo cerrado de E4, tope por seguidor |
| Acoso (solicitudes masivas) | tope 20/día, bloqueo, reporte |
| Regulatorio | todo paper; exposición a terceros requiere revisión legal registrada |
