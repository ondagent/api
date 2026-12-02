# Changelog

Release notes for `ondagent/api` (Spanish, the project's working language). The version line is shared with the original monorepo: entries up to 0.13.1 come from `meschinidino/agent-trading` and are kept whole because the API, the web client and the landing shipped together; entries about the UI (`apps/web`) now belong to [`ondagent/web`](https://github.com/ondagent/web) and landing entries to [`ondagent/landing`](https://github.com/ondagent/landing). Versions here: **api 0.14.0** (web 0.14.0, landing 0.1.0 in their repositories).

## [Unreleased]

### Added
- **Ejecución por entorno, vista previa de política y una dirección un solo dueño (v0.21.0):** `EXECUTION_ENABLED` vuelve a leerse del entorno con default `false` (antes era una constante compilada), `ONDA_ENV=staging` sigue rechazándola al arrancar y `EXECUTION_MODE`/`EXECUTION_NETWORK` dejan de leerse: el modo se deriva del flag y la red queda fijada en devnet por config, así que el guard de deploy y el binario miran la misma variable. Nueva `POST /api/v1/swaps/policy-preview` (detrás de `FEATURE_SWAPS_GENERIC`): cotiza en mainnet con Jupiter, corre la **misma** política de E4 sobre la transacción y publica veredicto, razones, programas y deltas de saldo, sin crear confirmación, sin guardar quote, sin firmar y sin enviar nada — la única forma de ver la política juzgar una transacción viva mientras el despliegue sigue en devnet, donde Jupiter no cotiza. `POLICY_PREVIEW_RPC_URL` (mainnet, https, no devnet) selecciona el clúster de la vista previa y la ruta tiene rate limit por usuario. La migración `0011_wallet_address_owner` cierra el agujero del tope multiplicado por cuentas: una dirección con vinculación activa pertenece a una sola cuenta (`WALLET_ALREADY_BOUND` 409), desvincular la libera, y el índice único parcial existe en SQLite y en PostgreSQL. La migración **no** resuelve duplicados en silencio: si ya hay una dirección atada por dos cuentas, aborta nombrando las direcciones y deja el esquema en `0010`, con la consulta y el `UPDATE` para resolverlas documentados en el propio `.sql`.
- **E5b Copy como propuestas y bloqueo (v0.20.0, detrás de `FEATURE_SOCIAL`):** `POST /api/v1/copy` suscribe a un perfil público con un tope por operación que no puede superar el límite diario compartido (`COPY_CAP_EXCEEDED`), `DELETE /api/v1/copy/{leaderHandle}` cancela y devuelve el cupo pendiente, y `GET /api/v1/copy/proposals` muestra la cola del seguidor. Cada operación paper del líder emite, para cada seguidor activo, una **propuesta**: su propia confirmation con su quote y una reserva en el contador de USD 15; el seguidor tiene que confirmarla por el mismo gate, se cobra **una sola vez** aunque el confirm se repita, y el cupo se libera si la rechaza, si vence o si la suscripción se cancela. Una propuesta nunca se ejecuta sola y, si el cupo no alcanza, el seguidor recibe `copy_proposal_skipped` con `reason:"limit"` sin bloquear al líder. Nuevas rutas de bloqueo `POST/DELETE /api/v1/blocks/{userId}`: el bloqueo rompe la amistad, los follows en ambos sentidos y el copy en ambos sentidos, y suma el caso «bloqueado» a la matriz de visibilidad (ambos usuarios se responden 404). Migración aditiva `0010_blocks` con su down; `0009` ya había dejado `copy_subscriptions` y `copy_proposals`.
- **E5 Social paper: perfiles, amistades, follows y vista de cartera ajena (v0.19.0, detrás de `FEATURE_SOCIAL`):** `PATCH /api/v1/me/visibility` fija `private | friends | public` con `hideAmounts` (default privado y montos ocultos), `POST /api/v1/friends/requests` con tope de 20 por día y respuesta idempotente, `accept`/`decline` solo para el destinatario, `DELETE /api/v1/friends/{userId}` que rompe la amistad y los follows cruzados, follows unidireccionales solo sobre perfiles públicos (`FOLLOW_REQUIRES_PUBLIC`) y `GET /api/v1/users/{handle}` con `GET /api/v1/users/{handle}/portfolio` como **vista separada**: símbolo, peso y, solo si la visibilidad lo permite, monto agregado. Un perfil privado y uno inexistente responden el mismo `PROFILE_NOT_FOUND` 404, y la dirección on-chain de otro usuario nunca aparece. La matriz dueño/amigo/seguidor/desconocido/anónimo × `private|friends|public` está fijada como test de tabla. Migración aditiva `0009_social` con su down: crea `profiles`, `friend_edges`, `follows`, `copy_subscriptions` y `copy_proposals`, sin tocar tablas existentes. El bloqueo y el copy como propuestas llegan en el incremento siguiente: el contrato todavía no tiene ruta de bloqueo. El copy como propuestas llega en la etapa siguiente, sobre esas mismas tablas.
- **E4 Catálogo versionado y política de transacción (v0.18.0, detrás de `FEATURE_SWAPS_GENERIC`):** `GET /api/v1/catalog` y `GET /api/v1/catalog/pairs` publican el catálogo de mints con su versión, y la migración `0008_asset_catalog` siembra `asset_catalog` y `quote_policy`. Antes de presentar una firma, `txpolicy.go` parsea la transacción de Jupiter (mensajes legacy y v0, con las lookup tables resueltas por el cluster), exige una allowlist cerrada de programas, prohíbe approve/revoke/setAuthority/freeze y el cierre de cuentas, verifica que el fee payer sea la wallet atada y que cada destinatario de transferencia pertenezca al usuario o a la vault de Jupiter, y simula la transacción pidiendo el estado posterior de las cuentas del usuario: el origen tiene que bajar, el destino subir hasta `minOut`, y no puede haber una tercera cuenta del usuario en juego. Una violación falla la confirmation con `TX_POLICY_VIOLATION` sin enviar nada; no poder simular responde `POLICY_UNAVAILABLE` y **no** degrada a permitir. El veredicto queda en `quote_policy` y se publica en `GET /api/v1/confirmations/{id}` como `policy` con programas, razones y `balanceDeltas`. Tests negativos sintéticos por clase (delegate, cierre ajeno, transferencia extra, programa desconocido, fee payer, minOut, origen que no baja, simulación caída, v0 con lookup) sin red. La venta con firma de wallet sigue en `REAL_SELL_UNSUPPORTED`; detalle en `docs/specs/11-swap-policy.md`.
- **E3 Recibir y transferir (v0.17.0, detrás de `FEATURE_TRANSFERS`):** `GET /api/v1/wallets/{id}/receive` publica dirección, red, la allowlist de mints (SOL nativo y el USDC del clúster configurado) y una guía de depósito; el objeto `faucet` aparece **solo en devnet** y su URL sale de `DEVNET_FAUCET_URL`. `GET /api/v1/wallets/{id}/deposits` clasifica movimientos de solo lectura: un depósito es un delta positivo para la dirección, en USDC por balances SPL o en SOL por lamports, con los egresos y las transacciones fallidas excluidos y sin duplicar firmas; sin RPC responde `RPC_UNAVAILABLE` en vez de "no hay depósitos". Libreta de direcciones con etiqueta obligatoria y `ADDRESS_ALREADY_SAVED`. `POST /api/v1/transfers` crea una confirmation `kind:"transfer"` que pasa por `present → confirm → submit`: allowlist de mints (`MINT_NOT_ALLOWED`), destino propio o programa rechazado (`DESTINATION_NOT_ALLOWED`), enfriamiento de 24 h para destinos nuevos (0 en devnet, declarado en la respuesta), idempotencia por `transferId`, reserva contra el contador provisional compartido con `LIMIT_EXCEEDED` y su `LIMIT_NOTICE`, y valoración USD con USDC al peg y SOL por Jupiter (`PRICE_UNAVAILABLE` si falta). La firma se persiste antes de enviar y un envío de estado incierto se reconcilia, nunca se reenvía. Migraciones `0006_receive` y `0007_transfer_gate` aditivas con down transaccional; detalle en `docs/specs/10-transfers.md`.
- **E2 Vinculación de wallet con prueba de posesión (v0.16.0, detrás de `FEATURE_WALLET_EMBEDDED`):** `POST /api/v1/wallets/connected/challenge` emite un nonce de un solo uso dentro de un mensaje que fija dirección, red, **origen público exacto** y vencimiento de 5 minutos; `POST /api/v1/wallets/connected` exige ahora la firma ed25519 de esa dirección sobre ese mensaje guardado verbatim, la consume en la misma transacción que crea la vinculación y guarda **solo** dirección pública y proveedor (`privy` o `phantom-connect`), nunca claves. Nuevos `DELETE /api/v1/wallets/{id}` (desvincula conservando la fila como rastro) y `GET /api/v1/wallets/{id}/balances` (la dirección sale de la base, no de la query). Con el flag prendido el bind declarativo deja de aceptarse (`PROOF_REQUIRED`). El barrido periódico borra los desafíos usados o vencidos (son autorizaciones de cinco minutos, no registros) y una wallet desvinculada responde 404 en saldos como cualquier inexistente. Migración `0005_wallet_binding` aditiva con down transaccional. Detalle en `docs/specs/01-wallet.md`.
- **E1 Cuenta: ciclo completo con límite provisional compartido (v0.15.0, detrás de `FEATURE_ACCOUNT_V2`):** verificación de email con token de un solo uso hasheado, recuperación de contraseña que revoca todas las sesiones, handle único (`PATCH /api/v1/me`), sesiones listables y revocables (`GET /api/v1/settings/sessions`, `DELETE .../{id}` con 404 de ownership), exportación (`GET /api/v1/me/export`, sin hashes ni secretos) y borrado que anonimiza sin tocar el audit log, MFA TOTP opcional (RFC 6238, ventana ±1, obligatorio en el login cuando está activo), rate limit de login por **cuenta+IP** sobre la tabla `login_attempts` (compartido entre réplicas) y respuestas sin enumeración: `password/forgot` contesta 200 idéntico exista o no el email. Nuevo contador único `daily_limit_usage` (`USER_DAILY_LIMIT_USD`, default 15; `PER_ORDER_LIMIT_USD` derivado) compartido por transferencias, swaps y propuestas de copy, expuesto en `GET /api/v1/me/limits` con `provisional:true`, `window` de día calendario UTC y la nota literal `LIMIT_NOTICE` «límite provisional de USD 15, revisar antes de abrir al público» también dentro de `LIMIT_EXCEEDED`; `GET /api/v1/server-info` publica modo, red y flags para el badge PAPER/DEVNET. Migración `0004_account` aditiva con su `0004_account.down.sql` ensayado (arriba, abajo y arriba otra vez) contra PostgreSQL local; `EXECUTION_PER_PROPOSAL_CAP_USD`/`EXECUTION_DAILY_CAP_USD` quedan deprecadas. Detalle en `docs/specs/13-accounts.md`.
- **Contrato C0 de cuentas, wallets, transferencias, swaps y social (sin rutas servidas):** el contrato publicado suma la superficie de las etapas E1–E5 como entradas `stability:"unstable"` e `implemented:false` — verificación de email, reset, handle, sesiones revocables, borrado/exportación, MFA TOTP, límite provisional compartido (`GET /api/v1/me/limits`, `GET /api/v1/server-info`), vinculación de wallet con prueba de posesión, recibir/transferir con libreta y enfriamiento, catálogo de swaps con política de transacción y social paper con copy como propuestas. Cada entrada dice qué etapa la sirve y qué flag `FEATURE_*` la gatea; el servidor no registra ninguna todavía, así que la superficie viva no cambia y `apiVersion` sigue en 0.14.0. Nuevas specs `10-transfers`, `11-swap-policy`, `12-social` y `13-accounts`, con el literal obligatorio «límite provisional de USD 15, revisar antes de abrir al público» y ejemplos JSON en `docs/contract/fixtures/`. El test del contrato impide que una ruta planificada se sirva sin salir de la tabla, y valida que los fixtures parseen y conserven la nota exacta.
- **Compra tokenizada con firma en la wallet del usuario (v0.14.0, detrás de `EXECUTION_ENABLED`, sin deploy):** la quote se arma para la dirección de Phantom que el usuario conectó (`taker`), la confirmation la persiste y sin wallet conectada no se puede cotizar ni confirmar. Nuevo `POST /api/v1/wallets/connected` para atar la dirección y `POST /api/v1/confirmations/{id}/submit` para recibir la transacción firmada. Con ejecución encendida, `confirm` ya no envía nada: devuelve la transacción de Jupiter para firmar en Phantom (`awaiting_signature`), y el servidor verifica que los bytes firmados sean exactamente los que armó, que el fee payer sea la wallet atada y que la firma Ed25519 verifique antes de enviar. Después espera finalidad, reconcilia `actualOutAtomic >= minOutAtomic` sobre los saldos on-chain, registra la signature con idempotencia downstream (la firma persistida es la clave: un reintento reconcilia, nunca reenvía) y devuelve comprobante con signature, link al explorer según red, monto ejecutado y saldo resultante. El gas se toma del desglose de fees de Jupiter y se muestra antes de firmar; si falta SOL el servidor se niega a firmar con `INSUFFICIENT_SOL_FOR_GAS`. La elegibilidad queda declarada y explícita (`eligibility.status="declared"`, `verified=false`) en el catálogo y las tools MCP, sin inventar verificación. La ejecución real es solo compra, sobre USDC + SPYx/AAPLx/NVDAx, con topes 25/50 USD. `EXECUTION_NETWORK` selecciona la red (devnet para el ensayo) y el ensayo del path del servidor vive en `backend-go/cmd/devnet-rehearsal`. `EXECUTION_ENABLED` sigue en `false` en producción y no hay deploy en este cambio; detalle y alcance probado en `docs/specs/09-signed-execution.md`.

### Added (antes de 0.14.0)
- **Backend PostgreSQL opt-in y ensayo de importación (BER-13):** el backend Go puede abrir PostgreSQL en lugar del archivo SQLite con `ONDA_DB_BACKEND=postgres` y `DATABASE_URL`; sin esas variables nada cambia y SQLite sigue siendo el motor de BER-10. Esquema versionado en `backend-go/internal/onda/migrations/postgres/` con tabla `schema_migrations`, aplicado por `onda-api migrate` y verificado al arrancar (falla cerrado si la versión no coincide). Las consultas de features no cambiaron de forma: una capa de dialecto reescribe `?`, `rowid` y `INSERT OR IGNORE`, y `REAL`/`INTEGER` se mapean a `DOUBLE PRECISION`/`BIGINT` para conservar precisión de montos, fees y timestamps ISO. La cadena de auditoría se serializa con `pg_advisory_xact_lock` para seguir siendo lineal entre procesos. Importador `onda-dbimport` repetible y verificable (transacción única, digests por tabla, integridad referencial, cadena recomputada antes del commit, `-verify-only`, `-reset`). La misma suite corre sobre ambos motores con `ONDA_TEST_PG_URL`, y `backend-go/scripts/rehearsal-postgres.sh` reproduce el ensayo local. Sin despliegue, sin cambios de contrato y sin tocar ACR ni la configuración de despliegue; límites y pendientes en `backend-go/POSTGRES-REHEARSAL.md`.
- **Reversión PostgreSQL → SQLite con conciliación del delta (BER-15) y suite PostgreSQL en CI (BER-14):** `onda-dbexport` parte del SQLite previo al corte y de PostgreSQL (snapshot de solo lectura) y produce un SQLite nuevo sin modificar ninguna de las dos entradas. Clasifica por tabla filas sin cambio, actualizadas, agregadas y borradas contra una política explícita (auditoría solo-append, revocaciones que no se revierten, estados terminales fijos), verifica conteo y digest canónico por tabla, integridad referencial y el recomputo completo de la cadena de auditoría, conserva `seq` como `rowid`, aborta ante divergencia sin dejar salida parcial y emite un informe JSON sin filas ni secretos. Pruebas con PostgreSQL real: ciclo import → escrituras HTTP en PostgreSQL → export → la aplicación arranca sobre el SQLite, más casos de fallo; `backend-go/scripts/rehearsal-rollback.sh` lo reproduce. Nuevo workflow `.github/workflows/postgres.yml` corre la suite sobre un servicio `postgres:17`, separado de `ci.yml` y de los workflows de release. Procedimiento y límites en `backend-go/POSTGRES-ROLLBACK.md`.
- El barrido de confirmaciones vencidas comprueba el resultado del `UPDATE` antes de escribir auditoría, así que dos réplicas (o un confirm concurrente) ya no pueden dejar dos eventos `expired` para la misma confirmación.
- **Contrato publicado y versionado (split de repositorios):** `docs/contract/api-contract.json` lista rutas, guardas de auth, flags y las 7 tools MCP con su schema, bajo `apiVersion` = `VERSION`. Un test de Go (`TestContractFileMatchesRoutes`) falla si el archivo queda desactualizado respecto del router. `ondagent/web` fija la versión que apunta y verifica sus rutas contra este archivo en CI.
- CI verifica que el código del backend Go y del agente no introduzca referencias al firmante de la web.

### Changed
- **Repositorio dividido en tres:** la web pasó a `ondagent/web` y la landing a `ondagent/landing`. La versión del contrato de API no cambia (0.13.1).
- **API solo Go:** se retiran Fastify, su imagen de rollback y el workspace Node del backend. Se conservan el contrato HTTP/MCP y los fixtures históricos como pruebas Go offline.
- La imagen Go non-root no construye Web; acepta un dist precompilado con SHA-256 verificado para conservar el mismo origen. CI usa un dist sintético y prueba arranque y persistencia en un volumen nuevo. El runbook prepara un candidato local desde el SHA probado y define promoción manual por digest y rollback Go con un solo escritor.
- CI propio: jobs `node`, `go` (incluye la verificación del contrato) y `go-image`. Producción sigue desplegándose desde el monorepo original; el build de imagen desde estos repos está documentado, no ejecutado, en `deploy/README.md`.
- Docs: la guía de la web (`docs/dev-setup.md`, `docs/privy-wallet-poc.md`) se movió a `ondagent/web`; la ruta de claves de `tools/devnet-rehearsal` ya no apunta a un directorio de la máquina de quien lo escribió.

### Added (antes del split)
- **Backend de Onda en Go, vía de paridad (refs DIN-46, borrador sin deploy):** `backend-go/` implementa el mismo API que `apps/api` como target de build independiente — mismas rutas, campos JSON, status y códigos de error, sesión/CSRF, gate de confirmación con supersede y TTL, cadena de auditoría sha256 byte-exacta, 7 tools MCP sin autoridad de ejecución, OAuth 2.1 y SSE. Lee el mismo archivo SQLite de producción sin migración (reglas de boot de DIN-25/DIN-30 portadas: journal existente respetado, `busy_timeout`, retry acotado, 0 bytes vs corrupto). Driver `modernc.org/sqlite` (Go puro, sin CGO) y `golang.org/x/crypto` para verificar los hashes argon2id de Node. Probes: suite offline `go test ./... -short` (~6 s, 38 tests), replay shadow de 76 requests idénticos contra Node, cadena escrita por Node verificada y extendida por Go y viceversa, SSE vivo 1m32s. Node sigue siendo el runtime desplegado y `VERSION` no cambia; rollout en `deploy/README.md`. Detalle y límites en `backend-go/MIGRATION-REPORT.md`.

### Changed (antes del split)
- CI suma el job `go` (gofmt, vet y suite offline) en paralelo al job de Node.

## [0.13.1] - 2026-11-29

### Added
- **Desarrollo local de la web contra la API pública (DIN-54):** `apps/web/vite.config.ts` proxea `/api`, `/mcp`, `/oauth`, `/.well-known` y `/health` al origen público (`ONDA_API_TARGET`, sobreescribible), así que un frontend local funciona sin CORS y sin backend. La cookie de sesión (`localhost`, `Path=/`, `HttpOnly`, `SameSite=Lax`, sin `Secure`) sobrevive al proxy sin cambios. Nueva guía probada de punta a punta en [`docs/dev-setup.md`](docs/dev-setup.md), con el camino local en Go (`PAPER_PLAN_ENABLED=true`, `EXECUTION_ENABLED=false`) y los límites de ensayar contra producción.

## [0.13.0] - 2026-11-29

### Added
- **Aportes programados y desvío del plan (DIN-52, DIN-49):** la revisión del plan guarda un día de aporte (1–28). Cuando llega, el servidor registra una expectativa por período (`paper_plan_offers`) y nada más: no cotiza, no propone ni compra solo. La expectativa se materializa al guardar el plan, al arrancar y cada 5 minutos, siempre idempotente por período, así que sobrevive a un reinicio sin estado en memoria. `POST /api/v1/paper-plan/offers/{id}/prepare` convierte un aporte vencido en una propuesta por el mismo gate (tope y revisión incluidos), reusa la propuesta pendiente si existe y falla cerrado dejando el aporte visible. El informe suma `shortfallUsd` por revisión y la pantalla lo muestra en lenguaje llano. Ensayo local en Go, `PAPER_PLAN_ENABLED=false` por defecto y sin despliegue.

## [0.12.0] - 2026-11-29

### Added
- **Pantalla de plan en la web (DIN-51, DIN-49):** `/plan` muestra el plan vigente, permite crearlo y editarlo sin pasar por el chat, lista el historial de revisiones con su vigencia UTC y renderiza el informe mensual del ledger, todo en ES/EN. Solo aparece con `paperPlanVersion: 1`; con Node muestra un aviso y no llama ninguna ruta. Las escrituras llevan `requestId` y el servidor las deduplica (nuevo `GET /api/v1/paper-plan/revisions`), y los códigos `PLAN_CHANGED` y `PLAN_DATA_UNAVAILABLE` se traducen en la UI. Las tablas del plan se crean al arrancar con reintentos dentro del presupuesto de boot y el proceso falla cerrado si el volumen sigue tomado. Sin despliegue; `PAPER_PLAN_ENABLED=false` por defecto.

## [0.11.0] - 2026-11-29

### Added
- **Plan paper y actividad mensual (DIN-50, DIN-49):** en un ensayo local con Go, guardá un objetivo mensual de compras y un tope opcional por activo. La web y MCP comprueban el mismo tope antes de crear una propuesta; la firma web vuelve a verificarlo. El informe UTC compara compras conciliadas con la versión del plan vigente en cada fill y distingue las comisiones conocidas de las que no se registraron. `PAPER_PLAN_ENABLED=false` por defecto; sin cambio de despliegue ni de ejecución real.

## [0.10.2] - 2026-11-29

### Fixed
- **Imagen Go sin root (refs DIN-47):** ejecuta como UID/GID 65532 y prepara `/data` con ese propietario para volúmenes Docker nuevos. CI construye la imagen y verifica el usuario; los volúmenes restaurados y Azure Files requieren verificar permisos por separado. Sin despliegue.

## [0.10.1] - 2026-11-29

### Changed
- **Auditoría de diseño manual de las superficies de la demo (refs DIN-44):** como la herramienta de auditoría automática no estaba disponible en el entorno de trabajo, se hizo el pase manual de las 10 categorías sobre Chromium real. Correcciones: targets táctiles de 44 px en chips, tabs, copiar, tour y banner en móvil o puntero grueso; código del panel de agente a 12 px; `color-scheme: dark` en `:root` (scrollbars y controles nativos); banner demo más compacto en móvil; se quitan los tres botones de bienvenida que duplicaban a los prompts sugeridos.
- **Docs:** `docs/roadmap.md` (fila 1.4, demo del producto) y spec 07 §5.8 (panel "Conectá tu agente", prueba `tools/list` server-side, reglas de la sesión demo para el MCP). Sin cambios de API.

## [0.10.0] - 2026-11-29

### Added
- **Demo del producto, un clic y sin registro (refs DIN-44, alcance demo interna):** botón "Probar sin registrarme" que crea un usuario efímero (`demo-…@demo.onda.invalid`, sin contraseña, no puede hacer login ni registrarse con ese dominio) con una paper wallet y US$ 1.000 USDC paper, la misma cookie de sesión que un login normal y un banner visible "Demo · paper". Vence a las 24 h (`DEMO_TTL_HOURS`): la sesión y sus tokens MCP dejan de servir y un barrido cada 5 minutos borra usuario, wallet, ledger, quotes, confirmaciones, órdenes y tokens (el audit log encadenado se conserva sin datos personales). Rate limit por IP (`DEMO_PER_IP_PER_HOUR`, default 3), tope global de sesiones activas (`DEMO_MAX_ACTIVE`, default 200 → 503) y un solo token MCP activo por demo; las demos no autorizan clientes OAuth. Detrás de `DEMO_MODE_ENABLED` (default `false`: `POST /api/v1/demo/session` responde 404 y `/health` informa `demoModeEnabled`). Con `TRUST_PROXY=true` el límite por IP usa `X-Forwarded-For` (necesario detrás del ingress de Azure). `EXECUTION_ENABLED` no se toca.
- **Tour guiado de primera vez (ES/EN):** 5 pasos (pedir en el chat, cotización y tarjeta, deslizar para firmar, recibo y saldo, ficha del activo y agente) con Saltar, Esc, foco accesible y "Ver tour" para repetirlo.
- **Panel "Conectá tu agente":** crea el token con un clic y arma bloques copy-paste para Claude Desktop (`mcp-remote`), Cursor y curl con la URL real de `/mcp` y el token de una sola vez; "Probar conexión" (`POST /api/v1/settings/mcp-test`) llama `tools/list` desde el servidor y muestra cuántas herramientas respondió. Verifica el token y el MCP de Onda, no el cliente del usuario.
- **Prompts sugeridos en el chat (español primero)** y un intent determinístico de ficha: "dame la ficha de NVDAx" abre la ficha del activo (precio en vivo de Jupiter), sin cotizar ni crear confirmación. El parser ahora también reconoce el ticker `NVDAx`/`SPYx`/`AAPLx`.

### Changed
- Tabla nueva `demo_users` (migración idempotente, no toca `users`). `/api/v1/me` devuelve `demo` con el vencimiento.

## [0.9.0] - 2026-11-28

### Added
- **OAuth 2.1 para el MCP de Onda, roadmap 1.3 (detrás de `MCP_OAUTH_ENABLED`, default `false`):** Onda actúa como authorization server para clientes MCP. Publica metadata de recurso protegido (RFC 9728, `/.well-known/oauth-protected-resource[/mcp]`) y del servidor de autorización (RFC 8414), registro dinámico de clientes públicos (RFC 7591, redirects https o loopback, rate limited), authorization code con PKCE S256 obligatorio, binding de audiencia con `resource` (RFC 8707) e `iss` en la respuesta (RFC 9207), refresh tokens rotativos con revocación de la conexión si se reutiliza uno, y revocación RFC 7009. La pantalla de consentimiento corre dentro de la sesión web existente (login, CSRF, el usuario puede reducir permisos). Los tokens son opacos y se guardan solo como hash. Mismos tres scopes cerrados (`read:portfolio`, `quote`, `propose`); no existe scope `execute` ni `confirm`. Las conexiones OAuth aparecen en Settings con vencimiento (90 días máximo) y se revocan al instante, venciendo las propuestas pendientes creadas bajo esa conexión. Con el flag apagado todo endpoint OAuth responde 404 y `/mcp` se comporta como en 0.7.1; los API tokens de 90 días siguen funcionando con el flag prendido o apagado. 13 tests con el cliente OAuth oficial del SDK de MCP contra HTTP real local. **No se probó con ChatGPT, Claude ni Cursor**, y no se prendió en producción.

## [0.8.0] - 2026-11-28

### Added
- **PoC de wallet embebida Privy en devnet, apagado por defecto (refs AGEN-49):** panel "Wallet Onda (prueba devnet)" tras `VITE_PRIVY_ENABLED`, aislado como isla React cargada con `import()` (sin cambio en el bundle con el flag apagado). Login por email, dirección, saldo devnet y transferencia de prueba (máx. 0,005 SOL) que exige confirmación explícita en pantalla antes de pedir la firma y muestra recibo solo `finalized`. Onda no usa signers delegados ni `showWalletUIs: false`, y el backend y el MCP no tienen signer ni secreto. Tests unitarios, DOM y estáticos del gate. **El login real con código de email, la firma y el envío live quedan sin probar**; sin compatibilidad Jupiter. Ver `docs/privy-wallet-poc.md`.

## [0.7.2] - 2026-11-28

### Added
- **Clave de prueba local para el ensayo devnet (refs DIN-40):** si `DEVNET_KEYPAIR_PATH` apunta a un keypair (arreglo JSON de 64 bytes, formato `solana-keygen`), el ensayo lo usa como emisor en lugar de generar una clave y pedir `requestAirdrop` (que devuelve 410). El archivo debe tener permisos 0600 y estar fuera del repo o en una ruta ignorada por git (`.devnet-keys/` ya lo está). Se verifica el genesis y un saldo finalizado suficiente; si falta saldo, se detiene e imprime la dirección pública para fondearla una vez a mano con el faucet web. Se conservan todas las guardas: genesis exacto, aprobación de un solo uso, firma etiquetada como automatizada y recibo solo con la transacción `finalized`. La clave nunca se imprime ni aparece en errores. 7 tests nuevos con fixtures; la evidencia on-chain sigue pendiente de fondeo humano.

## [0.7.1] - 2026-11-28

### Added
- **Ensayo de transferencia aislado en Solana devnet (refs DIN-40):** `tools/devnet-rehearsal/` es una tool de test fuera del monorepo, sin dependencias de la app. Verifica el genesis exacto de devnet, fondea con `requestAirdrop` si el RPC lo permite, exige una aprobación de un solo uso con vencimiento y firma una transferencia de 0,001 SOL de prueba con una clave efímera generada en memoria. Genera recibo solo con la transacción `finalized`: mismos bytes, `meta.err = null`, delta del destinatario y débito del emisor iguales a lo aprobado. Si el envío queda incierto no reenvía, y solo consulta por la signature local. No usa la app, Phantom, Jupiter ni producción, y no reclama firma humana de wallet. 12 tests con fixtures. **El RPC público de devnet ya no sirve airdrops (HTTP 410 en 2026-11-28), así que la evidencia live de depósito y transferencia finalizada queda pendiente**; no se inventó.

## [0.7.0] - 2026-11-28

### Added
- **Wallet Solana en modo consulta (refs DIN-36):** conectá o desconectá Phantom desde la web para ver la dirección pública, SOL, USDC y los xStocks del registry en Mainnet. En Devnet se ven SOL y USDC de prueba, sin xStocks. El panel está separado del ledger paper y no solicita firmas ni habilita operaciones.

## [0.6.3] - 2026-11-28

### Added
- **CI para PRs y pushes a `main` (refs DIN-38):** instalación con lockfile congelado y caché del store de pnpm, build, tests y render del overlay kind. No despliega ni arranca un clúster.

### Fixed
- Los tests de MCP y SSE usan fixtures para Jupiter y Solana RPC en lugar de esperar a los servicios en vivo. Se mantienen los clientes HTTP reales contra el servidor local.

## [0.6.2] - 2026-11-28

### Fixed
- **Kubernetes local, sin cambios en Azure (refs DIN-34, reemplaza el diseño de PR #26):** overlay kind que usa la imagen del Dockerfile del repo, una réplica con `Recreate` y un PVC local. Incluye un ensayo con datos sintéticos de arranque, SSE, MCP y recuperación SQLite. Se retiraron los manifests de ingress y la recomendación inválida de un system pool AKS de un nodo B-series. AKS queda diferido; Gateway API y Azure Disk CSI son opciones futuras, no validadas por kind. Esta versión no se despliega en Container Apps como parte del cambio.

## [0.6.1] - 2026-11-28

> Diseño histórico (PR #26), reemplazado por 0.6.2. No aplicar sus manifests ni usar su presupuesto.

### Added
- **Diseño preliminar para correr Onda en AKS (PR #26, refs DIN-34):** borradores de manifests y opciones de almacenamiento y red, sin aprovisionar ni desplegar. Se conserva el antecedente en el PR original; la preparación vigente usa kind local.

## [0.6.0] - 2026-11-28

### Added
- **Updates en vivo por SSE — roadmap 1.1 (refs DIN-35):** nuevo endpoint autenticado `GET /api/v1/events` con la misma cookie de sesión web (sin sistema de auth nuevo; GET no muta, así que no exige CSRF como los POST del codebase). Eventos: `ready` al conectar; `quotes` (broadcast: precio y cambio 24 h por símbolo del registry con `asOf`, tick de 12 s servido desde el cache Jupiter `price/v3` de 60 s existente — ninguna fuente de precios nueva y como máximo 1 request por mint/minuto a Jupiter sin importar los clientes); `confirmation` (solo al dueño: `proposed/pending_confirmation/confirmed/executing/executed/rejected/expired/superseded/failed`, emitido desde las transiciones reales de la DB incluyendo expiración por barrido de 5 s y revocación de token MCP); y `portfolio` (solo al dueño tras `executed`/`failed`: señal liviana para que la UI refetchee el snapshot autoritativo de `/portfolio` + `/transactions`, sin duplicar la lógica de valuación en el payload). Heartbeat como comentario SSE cada 20 s (`: heartbeat`) que además cierra el stream de forma elegante cuando la sesión vence o se revoca (logout). Aislamiento por usuario probado con cliente SSE real sobre HTTP: dos sesiones simultáneas, A recibe su `confirmation` y B no recibe nada de A (y viceversa). La web se suscribe con `EventSource` (reconexión con backoff 1s→30s, indicador de estado en vivo en el header, tarjetas de confirmación y ficha del activo se actualizan con los eventos) y si SSE cae degrada al refresh de 30 s previo sin romperse; el stream se cierra al salir. Las reglas del gate no cambian: un refresh de cotización sigue creando una confirmation nueva (Q2) y SSE solo transporta eventos. El MCP no se toca (polling por Q-M4), `EXECUTION_ENABLED` sigue `false`, y las únicas env nuevas son `SSE_PRICE_TICK_MS`/`SSE_HEARTBEAT_MS` con defaults seguros documentados en `.env.example`. Tests nuevos deterministas (hub por usuario, snapshot del registry, expiración, aislamiento e2e por HTTP y reject vía A... (line truncated to 2000 chars)

## [0.5.5] - 2026-11-28

### Changed
- **Docs y landing sincronizados con el estado real del MCP (refs DIN-33):** el MCP de Onda está prendido en producción desde el 2026-11-27 (revisión `onda--0000006`, `/health` reporta `mcpEnabled:true`) como demo interna y fue probado end-to-end con un cliente MCP real (7 tools: quote → propose → pending → slide-to-sign físico → ejecutado paper). `README.md`/`README.es.md` y `docs/roadmap.md` ya no dicen que está apagado en Azure: indican cómo conectar (Settings → token → cualquier cliente MCP en `/mcp` con Bearer) y qué sigue pendiente (dominio propio Q-M3 para onboarding público, OAuth 2.1 en fase 1.3, H11 abierto). La landing marca la puerta MCP como `Live — internal demo` / `En vivo — demo interna` con la pista mínima de conexión. Se mantiene la honestidad vigente: paper solamente, `executionEnabled:false`, URL cruda de Azure sin dominio propio, sin directorios públicos. `serverVersion` pasa a 0.5.5 (toma efecto en el próximo deploy de la app; este PR de docs no requiere redeploy de la app).

## [0.5.4] - 2026-11-27

### Fixed
- **El boot de 0.5.2 no podía abrir la DB WAL existente en Azure Files (refs DIN-25):** contra la DB de producción (creada en WAL por 0.5.0, con `-wal`/`-shm` vivos en el share SMB), `openDb` forzaba `PRAGMA journal_mode=DELETE` antes de cualquier lectura, y ese switch exige un lock EXCLUSIVE que SMB no concede en ese momento: la revisión nueva crash-loopeaba con `DbBusyError` (`database is locked`, errcode 5) incluso booteando SOLA, mientras la 0.5.0 (WAL) abría la misma DB segundos después (AGEN-34). Repro local: contra una conexión WAL viva (o un holder `BEGIN EXCLUSIVE`), `PRAGMA journal_mode=DELETE` falla errcode 5 al instante incluso con `busy_timeout`, mientras un `SELECT` puro tiene éxito — el switch forzado es lo único que demanda el exclusivo. Fix: una DB existente (header válido; el modo detectado sale de leer el journal_mode vivo, sin forzar switch) se abre respetando su journal mode (log `[db] existing database ... respecting journal_mode=...`); `SQLITE_JOURNAL_MODE` solo se aplica al crear una DB NUEVA (default `DELETE` documentado, opt-in a `WAL` sin cambios). Además, el open+init ahora reintenta con backoff con jitter dentro de un presupuesto acotado de ~30s (`SQLITE_BOOT_BUDGET_MS` / `busyBudgetMs`) antes de levantar `DbBusyError`, porque un lock residual sobre SMB puede sobrevivir a una sola ventana de `busy_timeout` (AGEN-34: lock presente >3 min con la revisión nueva sola); `busy_timeout` por intento se mantiene, y el init idempotente converge tras un intento parcial. Lazy init RECHAZADO (registro en el PR): no hay readiness probe configurado en el container (ni `HEALTHCHECK` en el Dockerfile ni probes en Container Apps), el proceso solo escucha tras `openDb`, así que el presupuesto de reintentos ES el presupuesto de readiness durante la transición. NUNCA se borra una DB no vacía ni un sidecar `-wal`/`-shm` como recuperación; la tolerancia 0-byte de DIN-25 queda intacta. Tests nuevos (36/36, baseline 29): DB WAL existente con sidecars vivos abre,... (line truncated to 2000 chars)

### Changed
- **`SQLITE_BOOT_BUDGET_MS` (default 30000):** presupuesto total del retry del boot de SQLite, documentado en `.env.example` y en `deploy/README.md`. El journal mode de una DB existente ya no es gobernado por `SQLITE_JOURNAL_MODE` (eso solo vale para DBs nuevas desde 0.5.4).

## [0.5.3] - 2026-11-27

### Fixed
- **Clone desde cero roto en `pnpm install` (refs DIN-28):** `pnpm-workspace.yaml` solo allow-listeaba el build script de `esbuild`; en un clone fresco con pnpm 12 el install abortaba con `ERR_PNPM_IGNORED_BUILDS` para `argon2`, `bufferutil` y `utf-8-validate` (el Dockerfile ya pasaba esos `--allow-build` a mano, por eso prod nunca lo vio). Ahora `allowBuilds` declara los cuatro paquetes y el install limpio pasa sin `pnpm approve-builds` interactivo. Verificado en clone público anónimo: `pnpm install` → `pnpm build` → `pnpm test` 29/29.

### Changed
- **Quickstart reescrito en README EN/ES (refs DIN-28):** prerrequisitos explícitos (Node >= 24, pnpm 12.11.2 vía `packageManager`/`corepack`), advertencia de que la API no carga `.env` automáticamente (sin dotenv: hay que exportar las variables o sourcear el archivo), arranque web con `VITE_API_URL=http://localhost:3001` (sin eso el cliente llama al mismo origen y no encuentra la API en dev), notas de primer arranque (boot fail-closed contra Jupiter con reintentos por rate-limit del tier keyless, `./data/` escribible) y requisitos previos de `pnpm e2e`.
- **Sección "Run the Onda MCP locally" / "Correr el MCP de Onda localmente" en README EN/ES (refs DIN-28):** cómo prender `MCP_ENABLED`, crear el token en Settings y conectar un cliente MCP real contra `http://localhost:3001/mcp` (7 tools). Verificado con el cliente del SDK: token creado vía API, `listTools` + `onda_list_assets` + `onda_get_limits` OK.
- **`.env.example` documenta el serving de producción (refs DIN-28):** nota de que el archivo no se auto-carga y vars comentadas `SERVE_WEB`/`WEB_DIST` que el código lee en `apps/api/src/app.ts`.
- **`CONTRIBUTING.md` nuevo (refs DIN-28):** checklist corto de PR con la regla de paper trail (VERSION + CHANGELOG + refs sincronizadas) que antes vivía solo en las reglas del crew.
- **Conteo de tools MCP corregido a 7** en README EN/ES y `docs/roadmap.md` (quedó en 6 tras sumar `onda_get_asset_info` en 0.5.0).

## [0.5.2] - 2026-11-27

### Fixed
- **Boot de SQLite robusto sobre Azure Files / SMB (refs DIN-25):** `openDb` (apps/api/src/db.ts) ahora aplica `PRAGMA busy_timeout` (default 5000 ms, `SQLITE_BUSY_TIMEOUT_MS`) ANTES de `journal_mode`, así un solape de revisiones espera en vez de crash-loopear; un archivo preexistente de 0 bytes se borra y se recrea con un warning claro (path + tamaño), y un archivo no vacío que no abre NUNCA se borra: el boot falla con el error original envuelto en `DbCorruptError` (la seguridad de los datos manda sobre la liveness). Un lock que sobrevive al timeout falla con `DbBusyError` tipado. La inicialización de schema ya era idempotente (`IF NOT EXISTS` + chequeo de columna) y queda así para que un reintento tras init parcial converja. Nuevos tests: boot con archivo 0-byte (warning capturado), datos válidos que sobreviven un reopen sin unlink, archivo corrupto no vacío intacto, y solape con write lock sostenido que libera dentro del timeout y abre.
- **Journal mode seguro en SMB (refs DIN-25):** el default pasa de WAL a `DELETE` vía `SQLITE_JOURNAL_MODE` (configurable; `DELETE`/`TRUNCATE`/`WAL`/etc., inválido → `DELETE`). En Azure Files el WAL dejó dos incidentes (AGEN-28: archivo 0-byte que no abre en WAL sobre SMB; AGEN-31: segunda revisión con `locking protocol` porque la vieja retenía el lock WAL). `DELETE` usa journal de rollback efímero, sin archivos `-wal`/`-shm` persistentes sobre SMB; el costo (un writer por vez, lecturas bloqueadas durante un write) es aceptable para esta app single-replica/paper. En disco local confiable se puede volver a WAL con `SQLITE_JOURNAL_MODE=WAL`.

## [0.5.1] - 2026-11-27

### Changed
- Landing con demo guiada del flujo real (refs DIN-24).

## [0.5.0] - 2026-11-27

### Added
- **Ficha por activo (info + IPO/inception) en web y MCP (refs DIN-26):** `GET /api/v1/assets` y `GET /api/v1/assets/:symbol` devuelven la vista mergeada por activo (registry + datos vivos de Jupiter con cache server-side de 60s y fail-soft a null: precio, cambio 24h, volumen 24h, market cap del subyacente vía `stockData` de price/v3, holders, estándar Token-2022; + dataset curado tipado en `apps/api/src/asset-info.ts` con emisor xStocks/Backed, subyacente, exchange, sector y fecha IPO/inception — SPY 1993-01-22 inception, AAPL 1980-12-12 IPO, NVDA 1999-01-22 IPO — cada campo con `sourceName`/`sourceUrl`/`asOf`). Los campos sin fuente honesta y keyless (dividend yield) quedan null/ausentes: no se inventan números ni se cachean precios como estáticos.
- **MCP: nueva tool read-only `onda_get_asset_info`** (7 tools; scope existente `read:portfolio`, sin scopes nuevos y sin tool execution-adjacent): misma ficha tipada con fuente/asOf y `mode:"paper"`. Justificación: `onda_list_assets` debe seguir liviana para resolver símbolos; la ficha completa es una lectura distinta y opt-in.
- **Web: panel de ficha del activo en el rail** (sin modal: la app no tiene modales y el rail ya es el lenguaje de detalle), alcanzable desde las filas de watchlist y desde posiciones, en ES y EN (todas las strings nuevas en ambos diccionarios de `i18n.ts`), con nota de respaldo 1:1 xStocks, microcopy `Fuente: … · al …` para lo curado y precio desde el mismo path de Jupiter. Acento V1 `--lime` (#a8c256), sin colores nuevos.
- Tests: shaping del endpoint de assets incl. fail-soft con Jupiter caído, schema del dataset curado, y `onda_get_asset_info` con el cliente MCP real del SDK.

## [0.4.1] - 2026-11-27

### Changed
- Paleta de acento V1 Lima domado en landing + app (refs DIN-21).


## [0.4.0] - 2026-11-27

### Added
- **Onda MCP (fase 1.2, spec 07) detrás de `MCP_ENABLED` (default `false`; no prendido en Azure):** servidor MCP remoto Streamable HTTP stateless en `/mcp` sobre el mismo Fastify, con el SDK oficial `@modelcontextprotocol/sdk@1.32.2`. 6 tools sin tool de ejecución/confirmación: `onda_list_assets`, `onda_get_portfolio`, `onda_get_limits`, `onda_quote_swap`, `onda_propose_trade`, `onda_get_confirmation`. Signing siempre en Onda: `propose` devuelve `signingUrl` a `/confirm/<id>` (deep link que la web carga con la sesión normal) y el cliente solo hace polling.
- **API tokens por usuario:** endpoints `GET/POST/DELETE /api/v1/settings/mcp-tokens`, scopes cerrados `read:portfolio`/`quote`/`propose` (sin `execute`), secreto mostrado una sola vez, server-side solo SHA-256 hash, vencimiento 90 días (Q-M5). Revocar o vencer expira las confirmations pendientes creadas bajo ese token; `proposedVia {channel, tokenId, clientName, clientVersion}` queda en audit/confirmation y `decidedBy` sigue siendo el `userId` que firma en la web.
- **Settings UI en la web** (mismo sistema de diseño, sin tocar colores): panel "Agentes externos (MCP)" con lista de tokens (nombre/scopes/created/expiresAt/lastUsedAt), crear con secreto de un solo uso, revocar, frase de descubrimiento honesto de spec 07 §5.6 y endpoint desde `PUBLIC_BASE_URL`.
- Tests con **cliente MCP real** (SDK client por HTTP contra Fastify): lifecycle de tokens, tools/list, quote persistida→propose→poll, IDOR entre usuarios, scopes, token vencido/revocado y rate limit por token (60/min, quote 10/min, propose 5/min). Env nuevas: `MCP_ENABLED`, `PUBLIC_BASE_URL`.

## [0.3.2] - 2026-11-27

### Fixed
- Landing screenshots now match the site language. The EN landing no longer shows the app in Spanish ("Confirmá tu compra", "Deslizá para firmar", "Invertís/Recibís"): `site/assets/` now ships real captures per language (`en/` + `es/` — start, confirmation card, receipt) and the EN/ES toggle swaps the images with the copy. No pixel-edited translations; every screenshot is a straight render of the real app.

### Added
- English display seed in the app (`apps/web/src/i18n.ts`): all UI chrome in `apps/web` (header, auth, portfolio rail, confirmation card, receipt, prompts) renders in English via `?lang=en`, the header ES/EN switch, `localStorage onda-app-lang`, or an English browser locale; number formatting follows the locale. Scope is display strings only — the agent parser/chat still understands es-AR only: chat orders are always composed in Spanish, server agent prose is not machine-translated, and the English UI + landing caption disclose that. This is a UI seed, not English chat support.


## [0.3.1] - 2026-11-27

### Changed
- Landing copy: faster, shorter. Hero is now one idea at display size — "Your own personal broker." / "Tu broker personal." — with the mechanism + gate in a ≤22-word subline, one primary CTA above the fold (`Try the live demo`) and `Read the code` as a quiet text link. Below the fold compressed by ≥50% per section: 3 numbered one-liner steps with smaller screenshots, gate headline + 3 bullets, tighter two-doors table (MCP still `Spec · roadmap — not live`), and a 2-line paper-demo notice. Visible copy went from 645 to 270 words (text-node count on `site/index.html`, EN). Cold-dark terminal system unchanged; no new palette, serif, gradient text, or eyebrow chips.

## [0.3.0] - 2026-11-27

### Added
- Public landing page in `site/` (static, dependency-free, EN primary + ES toggle): real product screenshots, the confirmation-gate story, an honest paper-demo framing, and the BYOA/MCP door labeled as spec 07 / roadmap (not live). Ready to deploy on Cloudflare Pages (`wrangler.toml`, project `onda`); see `site/README.md`. All CTAs point to the live Azure app.

## [0.2.2] - 2026-11-27

### Changed
- Decisiones **Q-M1..Q-M5** de [07-onda-mcp.md](docs/specs/07-onda-mcp.md) registradas (Dino, 2026-11-27): auth v1 por API tokens (OAuth 2.1 → fase 1.3), directorios solo tras connects manuales probados + H11 cerrado, dominio propio obligatorio antes del onboarding público de MCP (Azure staging-only para `/mcp`), estado por polling sin push en 1.2, y tokens de agente con vencimiento a los 90 días con `expiresAt` visible y efecto de revocación al vencer. Sin código de producto.

## [0.2.1] - 2026-11-27

### Added
- Spec [07-onda-mcp.md](docs/specs/07-onda-mcp.md) (fase 1.2, solo especificación): Onda como servidor MCP remoto para agentes externos del usuario (BYOA), con catálogo de 6 tools sin tool de ejecución, auth por API tokens en v1 y firma siempre en la web de Onda.

### Fixed
- El diagrama de arquitectura y la documentación pública ya no nombran ninguna máquina personal: el componente de firma se identifica como servicio en el host del operador, y se neutralizaron las referencias personales en README (EN/ES), specs y deploy.

## [0.2.0] - 2026-11-27

### Added
- UI Terminal amable implementada en la web real desde el mockup aprobado: terminal oscura fría, confirmación como objeto de swap de Jupiter con slide-to-sign, layout con thread central, rail de portfolio y strip de precios en vivo.
- Branding de producto **Onda** — nombre de producto aprobado; reemplaza el wordmark interno "Agente Inversor" en la UI y el título. El repo sigue siendo `agent-trading`.
- Deploy público en Azure: Container Apps con web + API en el mismo origen, SQLite persistente en Azure Files, `deploy/Dockerfile` y `SERVE_WEB=true` para servir el build web same-origin. Vivo como "Onda — Tu agente inversor" en https://onda.wonderfulsky-b50ff12c.eastus.azurecontainerapps.io/ (resource group `rg-agent-trading-preview`, ~USD 20–30/mes).
- Flujo agéntico probado en vivo sobre la URL pública: register → wallet paper → depósito → compra paper de SPYx con slide-to-sign → portfolio e historial.

### Changed
- La dirección de diseño web cambió: la editorial C (PR #5, pulida en PR #6) quedó reemplazada por Terminal amable tras el teardown DIN-12 y se implementó en PR #7. La editorial C queda como antecedente histórico, no como dirección vigente.
- Documentación sincronizada con la realidad (README raíz bilingüe EN/ES, roadmap, spec 06, `deploy/README.md`): el producto está live, la audiencia de la demo es interna y las decisiones del proyecto quedan registradas.
- Licencia cambiada de MIT a Apache-2.0 (© 2026 Dino Meschini).

### Notes / todavía no está
- **Ejecución real apagada:** `EXECUTION_ENABLED=false`. Las compras son paper: quotes, precios, simulación y balances de la agent wallet son reales y en vivo; la acreditación paper es la única capa ficticia.
- **La firma real vía Phantom MCP sigue corriendo en el host del operador (single-tenant dev host today)** (la session vive ahí); no hay firma desde la API en Azure.
- **El modo Eve/LLM está apagado sin keys de modelo:** el chat corre con `AGENT_MODE=parser` (parser determinístico). El scaffold de Eve 1.5.0 existe pero no finge un LLM.
- **SSE decidido pero no implementado:** se eligió SSE sobre polling para el estado en vivo (Q3); es el próximo paso en fase 1.1, hoy no existe en el código.
- El mockup estático de diseño sigue vivo en https://agenttradingprev6cbfcf.z13.web.core.windows.net/ (solo mockup; no es la app).

## [0.1.0] - 2026-11-27

### Added
- MVP Track A (paper, sin fondos reales): usuarios (register/login con argon2, cookie httpOnly SameSite=Lax, CSRF en mutaciones, sesión de 8 h), paper wallet por usuario (ledger, sin claves) y wallet real del agente Phantom MCP como sistema view-only (DbjQ…pCcu).
- Faucet paper auditado (`paper_faucet`, tope 1000 USD), quotes reales de Jupiter en cada pedido (taker = agent wallet, slippage 50 bps backend-owned, hard reject price impact > 3%, warning > 1%), confirmation gate completo (proposed → pending_confirmation vía `/present` → executing con lease → executed/failed, un pendiente por usuario con supersede, TTL único `min(60s, quote 30s)`, idempotencia por `confirmationId`).
- Simulación real con `simulateTransaction` mainnet: primero la tx de Jupiter con taker = agent wallet (su error se registra tal cual); si falla por fondos, sustitución documentada `paper-substituted` (spec 01) que prueba la misma ruta con un taker fondeado. El monto acreditado es el `outAmount` de la quote persistida, etiquetado "simulado a quote", solo tras simulación OK.
- Portfolio con posiciones paper valuadas a precios Jupiter en vivo + balances reales on-chain de la agent wallet vía RPC; historial; audit log append-only con hash chain (`decidedBy` = userId autenticado).
- Chat con parser determinístico (alias SPYx/AAPLx/NVDAx, números es-AR) detrás de `AGENT_MODE=parser|eve`; scaffold Eve 1.5.0 real en `agent/` (instructions espejo + tools finas) sin fingir un LLM.
- Web mínima en español: registro/login, crear wallet, cargar USDC paper, chat, tarjeta de confirmación con countdown único, portfolio e historial. Todo rotulado "Modo demo paper".
- Seguridad: ownership 404, IDs UUID, CSRF, rate limits numéricos de spec 05 (20/min chat, 300 quotes/h global), topes paper 25 USD/propuesta y 50 USD/día, registry con boot check contra Jupiter (fail-closed), `EXECUTION_ENABLED=false`.

### Notes
- Specs: el paquete `docs/specs/**` se cerró contra la review gstack (20/20 hallazgos, PR #3) y el README raíz llegó en PR #2; esta es la primera versión con código de producto.
