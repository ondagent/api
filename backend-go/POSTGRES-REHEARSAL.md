# Onda API sobre PostgreSQL: soporte opt-in y ensayo local (BER-13)

> Estado: **ensayo local, sin despliegue**. SQLite sigue siendo el motor por defecto y
> el único que usa BER-10. Nada de este documento se aplicó a Azure, no se abrió acceso a
> datos reales, no se aprovisionaron recursos y no hubo corte ni merge.
>
> Lo que sigue describe el primer tramo técnico: el backend Go puede abrir un PostgreSQL
> en lugar del archivo SQLite, con esquema versionado, importación verificable y pruebas
> de paridad. La decisión de cortar, la topología de red, los costos de SKU y la ventana
> de conmutación quedan fuera y se listan al final como pendientes.

## 1. Alcance

Entregado en este tramo:

- **Backend PostgreSQL opt-in.** Un proceso elige motor con variables de entorno; sin ellas
  el comportamiento es el de hoy (SQLite, WAL, `busy_timeout`, reglas de boot de DIN-25/30).
- **Esquema versionado** en `internal/onda/migrations/postgres/`, aplicado por un comando
  explícito y verificado al arrancar (falla cerrado si la versión no coincide).
- **Persistencia Go** sobre el mismo código de features: las consultas siguen escribiéndose
  en forma SQLite y una capa de traducción las adapta.
- **Importador repetible y verificable** de SQLite a PostgreSQL con datos sintéticos.
- **Pruebas** de regresión SQLite, de paridad HTTP/MCP/OAuth/SSE/plan paper sobre PostgreSQL
  real local, del importador (incluido el rollback ante fallo) y de invariantes que cruzan
  procesos.
- **Este documento**, con el procedimiento de ensayo y de reversión.

No entregado, por decisión de alcance: red Azure/VNet/private endpoint, cotización de SKU,
cutover, acceso a datos o secretos reales, despliegue de imágenes, persistencia de SSE,
failover de base, PITR ensayado, prueba de carga.

## 2. Cómo se activa

| Variable | Default | Qué hace |
| --- | --- | --- |
| `ONDA_DB_BACKEND` | `sqlite` | `postgres` elige el pool PostgreSQL. Un valor desconocido avisa y se queda en SQLite; nunca cambia de motor en silencio. |
| `DATABASE_URL` | vacío | DSN de PostgreSQL (`postgres://...`). Requerido con `ONDA_DB_BACKEND=postgres`. |
| `ONDA_DB_AUTO_MIGRATE` | `false` | Aplica migraciones al abrir. Solo para laboratorio de un solo proceso. |
| `ONDA_PG_MAX_OPEN_CONNS` | `10` | Tope del pool por proceso. |
| `ONDA_PG_MAX_IDLE_CONNS` | `10` | Conexiones ociosas que se conservan. |
| `ONDA_PG_CONN_MAX_LIFETIME_MS` | `0` | Vida máxima de una conexión (`0` = sin límite). |

`DATABASE_PATH` y las variables `SQLITE_*` siguen aplicando solo al motor SQLite.

Un `dbPath` que empieza con `postgres://` o `postgresql://` también selecciona PostgreSQL,
lo que permite elegir motor por instancia en pruebas sin tocar el entorno del proceso.

## 3. Esquema versionado

- `migrations/postgres/0001_init.sql` es la versión 1, embebida en el binario.
- `schema_migrations(version, checksum, applied_at)` registra qué se aplicó y con qué hash.
- `onda-api migrate` aplica las migraciones pendientes, cada una en su transacción y bajo
  `pg_advisory_xact_lock`, y se niega a continuar si un archivo ya aplicado cambió de
  checksum.
- **Servir no migra.** El arranque compara la versión aplicada con la que espera el binario
  y falla con un mensaje que pide `onda-api migrate`. Dos réplicas no compiten por alterar
  el esquema, y una imagen vieja contra una base nueva no arranca a medias.

La migración crea las 16 tablas del esquema SQLite más las 4 del plan paper, el índice único
parcial `one_pending_per_user` y los índices del plan. Las migraciones son solo hacia
adelante: este tramo no incluye migraciones de baja, porque volver a SQLite no es volver una
migración de esquema (ver §8).

### 3.1 Dos roles: quién migra y quién sirve (BER-41)

En producción las migraciones las corre el **dueño** de las tablas (`ondaadmin`) y la
aplicación sirve como otro rol (`onda_app`). Una migración que crea tablas como el dueño deja
al rol de la aplicación sin ningún privilegio sobre ellas: la app arranca y responde 500
(`permission denied`, SQLSTATE 42501) en la primera consulta. Por eso existe
`0012_grants`, y por eso no alcanza con «dar permisos a mano»: los próximos objetos volverían
a nacer cerrados.

| Pieza | Cómo funciona |
| --- | --- |
| Rol runtime | `ONDA_APP_ROLE`, default `onda_app`. El migrador lo pasa a cada transacción con `SET LOCAL onda.app_role`, así el archivo de la migración no cambia de checksum según el entorno. |
| Dueño | El rol que corre `onda-api migrate`. Los `GRANT` nombran objetos, no dueños, así que no hay ningún nombre de dueño escrito en la migración. |
| Permisos | Matriz explícita por tabla y por operación (`S I U D` medidos contra el código real), más `USAGE` en las seis secuencias que la app incrementa. Nada de `GRANT ON ALL TABLES` ni de `ALTER DEFAULT PRIVILEGES`: una tabla nueva no queda abierta por accidente. |
| `schema_migrations` | `SELECT`, con `REVOKE` explícito de `INSERT`, `UPDATE`, `DELETE` y `TRUNCATE`: la app lo lee, no lo escribe. |
| Rol ausente | En devnet o local no existe `onda_app`: la migración avisa con un `NOTICE` y no hace nada. Si el rol se crea después, se vuelve a aplicar la 0012 a mano (es idempotente): `psql "$DATABASE_URL" -f internal/onda/migrations/postgres/0012_grants.sql`, o `DELETE FROM schema_migrations WHERE version='0012_grants'` y `onda-api migrate` de nuevo. |

La migración anota en `migration_grant_audit` cada permiso que concedió o revocó. Su `.down`
lee ese libro y devuelve exactamente eso, así que no toca un permiso que ya existía antes y
un segundo `migrate` la vuelve a aplicar completa. El ensayo arriba-abajo-arriba con dos
roles reales está en `internal/onda/pg_grants_test.go` y corre en la suite PostgreSQL.

## 4. Qué cambia respecto del esquema SQLite

Tres diferencias de tipos y una columna, todas para conservar datos idénticos:

| SQLite | PostgreSQL | Motivo |
| --- | --- | --- |
| `REAL` | `DOUBLE PRECISION` | `REAL` en PostgreSQL es 32 bits; SQLite guarda 64. Montos y `price_impact_pct` no pueden perder precisión. |
| `INTEGER` | `BIGINT` | `INTEGER` en PostgreSQL es 32 bits; SQLite guarda enteros de 64. `fee_lamports`, `slot` y `slippage_bps` necesitan el rango completo. Una prueba usa `9007199254740993` justamente para cubrirlo. |
| TEXT con fechas ISO | sin cambio | Los timestamps se quedan TEXT con la misma forma que escribió Node, así que expiraciones y comparaciones de rango son idénticas y no hay conversión de zona horaria. |
| `rowid` implícito | columna `seq BIGSERIAL` en `audit_log`, `confirmations`, `executions` | PostgreSQL no tiene `rowid`. El orden de inserción es un contrato: la cadena de auditoría, la cabeza de la cadena de confirmaciones y «la última ejecución de una orden» dependen de él. |

Las consultas de features no cambiaron de forma: `internal/onda/dialect.go` reescribe `?` a
`$n`, `rowid` a `seq` y `INSERT OR IGNORE` a `ON CONFLICT DO NOTHING`, sin tocar literales de
texto. `TestRowidQueriesTargetTablesWithSeq` recorre los fuentes y falla si alguien agrega
una consulta con `rowid` contra una tabla que no tiene `seq`; sin esa guarda, esa consulta
devolvería cero filas en silencio, porque los helpers tragan el error.

Dos lugares no comparten sentencia y tienen variante explícita: el esquema del plan paper
(lo crea la migración, el `ALTER` de SQLite no aplica) y el rollup mensual del ledger
(`substr(x,-6)` y booleanos sustituidos por `right()`, `left()` y un literal booleano).

## 5. Integridad y concurrencia

- **Cadena de auditoría.** `AppendAudit` en PostgreSQL toma `pg_advisory_xact_lock` en una
  transacción que abarca leer la cabeza e insertar. El resultado es una única cadena lineal
  aunque escriban varios procesos: un mutex Go no coordina réplicas.
- **Una confirmación pendiente por usuario.** Se conserva el índice único parcial, que
  PostgreSQL admite directamente (en MySQL habría que rediseñarlo, ver BER-12).
- **Barrido de vencidas.** El `UPDATE ... WHERE id=? AND status='pending_confirmation'` es
  la toma del trabajo: ahora se comprueba su resultado antes de escribir auditoría, así que
  dos réplicas barriendo a la vez dejan un solo evento `expired` por confirmación (antes se
  podía duplicar el evento, también con una confirmación concurrente en un solo proceso).
- **Códigos OAuth y refresh.** Siguen siendo de un solo uso por el `UPDATE` condicional
  sobre `used_at`; la suite de OAuth (replay de código, rotación de refresh, revocación)
  corre igual contra ambos motores.

## 6. Importador

```bash
# desde backend-go/
go run ./cmd/onda-api migrate                          # requiere ONDA_DB_BACKEND=postgres
go run ./cmd/onda-dbimport -source ./data/app.sqlite -reset
go run ./cmd/onda-dbimport -source ./data/app.sqlite -verify-only
go run ./cmd/onda-dbimport -source ./data/app.sqlite -reset -json > reporte.json
```

Garantías:

- **No escribe en el origen.** Abre SQLite en modo lectura (`mode=ro`) y lo trata como
  autoridad.
- **Todo o nada.** Copia todas las tablas dentro de una transacción; cualquier error de
  copia o de verificación hace `ROLLBACK` y el destino queda como estaba.
- **Orden determinista.** Lee cada tabla por `rowid`/`id` y copia `rowid` a `seq` donde
  corresponde, así que el orden de auditoría y de confirmaciones se conserva exacto.
- **Verifica antes de commitear**, dentro de la misma transacción: conteo y digest canónico
  por tabla (tipo + valor, NULL distinto de `0` y de `""`), integridad referencial con las
  mismas consultas en ambos lados, y recomputo completo de la cadena de auditoría sobre las
  filas importadas. Un `prev_hash` alterado en el origen aborta la importación.
- **Repetible.** Misma fuente y `-reset` producen los mismos conteos y digests; `-verify-only`
  compara un destino que no importaste vos.
- **Sin filtrar datos.** Solo imprime conteos, digests y duraciones; el DSN se muestra con la
  contraseña redactada. Los hashes de contraseña se copian tal cual, nunca se imprimen.
- **Anomalías visibles, no corregidas.** Si el origen ya tiene referencias colgadas, la
  comprobación las muestra igual en ambos lados; el importador no «arregla» datos.

`-reset` trunca las tablas destino con `RESTART IDENTITY` dentro de la transacción y luego
reajusta las secuencias. Sin `-reset`, importar sobre un destino poblado falla por clave
duplicada y revierte: es la prueba de que el rollback funciona.

## 7. Ensayo local

```bash
backend-go/scripts/rehearsal-postgres.sh                 # contenedor efímero + suite completa
SEED=/tmp/sintetico.sqlite backend-go/scripts/rehearsal-postgres.sh
```

El script levanta `postgres:17` en `127.0.0.1:55432`, aplica migraciones, importa la fuente,
re-verifica con una sesión nueva y corre `go test ./... -short` con `ONDA_TEST_PG_URL`. Al
salir, destruye el contenedor.

### Medido en esta máquina (macOS arm64, Docker 28.4, PostgreSQL 17.12, `en_US.utf8`)

| Paso | Tiempo |
| --- | --- |
| Arranque del contenedor `postgres:17` (imagen ya presente) | ~2 s |
| `onda-api migrate` (esquema vacío) | <1 s |
| Import + verificación del fixture `testdata/seed-app.sqlite` (8 filas, 19 tablas) | 0,14 s |
| Import + verificación de una fuente sintética de 100.008 filas (20.001 confirmaciones, 20.000 ejecuciones, 40.001 movimientos de ledger, 2 de auditoría) | 2,5 s |
| `-verify-only` de esa misma fuente | 0,54 s |
| Suite Go completa con PostgreSQL como motor | 10,6 s |
| Suite Go completa con SQLite (línea base) | 6,2 s |
| Script de ensayo de punta a punta | ~15 s |

Son números de laboratorio en una laptop, no un dimensionamiento ni un SLO. No se midió
tráfico, concurrencia de usuarios ni latencia HTTP bajo carga.

### Evidencia de las pruebas

La misma suite se ejecuta dos veces cambiando solo el motor: `go test ./... -short` con y sin
`ONDA_TEST_PG_URL`. En PostgreSQL, cada test recibe un esquema propio migrado al vuelo y se
borra al terminar.

- **Regresión SQLite:** las 38 pruebas previas siguen pasando sin cambios de comportamiento
  (boot, journal, busy, corrupto, cadena escrita por Node, login con hash de Node, replay
  HTTP de 76 requests, contrato, MCP, OAuth, SSE, plan paper).
- **Paridad sobre PostgreSQL:** las mismas pruebas de contrato HTTP, MCP, OAuth (PKCE,
  replay de código, rotación de refresh, revocación), SSE autenticado, demo y plan paper
  (incluido el informe mensual con límites de mes y fees exactos) pasan contra el motor real.
  El test de login usa el seed escrito por Node: la sesión, el `csrfToken` y la cookie
  funcionan sobre PostgreSQL sin cambios de contrato.
- **Importador:** cobertura de las 19 tablas con una fuente sintética que llena cada columna,
  repetibilidad con digests idénticos, verificación posterior al commit por conexión nueva,
  rechazo y rollback sin `-reset`, y rechazo con rollback cuando la cadena de auditoría del
  origen está alterada.
- **Esquema:** paridad de columnas contra el esquema SQLite (solo se admiten las tres `seq`),
  tipos de 64 bits para dinero y fees, timestamps TEXT, y arranque fallido con versión de
  esquema distinta.
- **Concurrencia:** 60 appends de auditoría desde dos pools dejan una cadena lineal y
  verificable sin hashes repetidos; 12 confirmaciones pendientes concurrentes dejan pasar
  exactamente una; dos réplicas barriendo vencidas escriben un solo evento `expired`.

## 8. Reversión

- **Antes de la primera escritura en PostgreSQL:** detener la revisión candidata y volver a
  la revisión conocida con el SQLite intacto como único escritor. El importador nunca
  escribe en el SQLite, así que esa copia sirve como autoridad. No hay nada que deshacer en
  PostgreSQL: basta con descartar el servidor o su base.
- **Después de la primera escritura en PostgreSQL:** exportar y conciliar el delta con
  `onda-dbexport` (BER-15), que parte del SQLite previo al corte, verifica por tabla, la
  integridad referencial y la cadena de auditoría, y aborta ante divergencia. Procedimiento,
  garantías y límites en `POSTGRES-ROLLBACK.md`. Requiere detener los escritores primero.
- Mantener el SQLite original intacto y restringido hasta terminar el período de
  observación, y retirarlo por separado.

## 9. Límites: qué falta para solapar revisiones sin corte

Una base compartida resuelve los datos, no el estado del proceso. Esto es lo que hoy sigue
viviendo en cada réplica o que no se probó:

1. **SSE es local al proceso.** `EventHub` no comparte suscripciones y no hay replay: una
   conexión abierta contra la revisión A no recibe eventos emitidos por la B. Para solapar
   revisiones, el cliente tiene que reconectar y volver a pedir estado; la entrega sin
   pérdida requiere checkpoint/replay explícito, que no existe. No se promete persistencia
   de SSE.
2. **Límites de tasa en memoria.** Por usuario, por IP, por token MCP y el presupuesto
   global de quotes son contadores por proceso. Con dos réplicas el límite efectivo se
   duplica; no se agregó coordinación.
3. **Tickers y barridos corren en cada réplica.** El barrido de vencidas y el registro de
   aportes del plan están protegidos por `UPDATE`/índices idempotentes, pero el ticker de
   precios y la caché de clientes MCP (`mcpClients`) son por proceso. `BootCheck` también
   corre por proceso contra Jupiter.
4. **Colación.** Las fechas se comparan como texto; el ensayo usó la colación por defecto de
   la imagen (`en_US.utf8`) y el informe mensual con límites de mes pasó, pero conviene crear
   la base con `LC_COLLATE=C` en Azure para eliminar la dependencia de locale.
5. **No probado todavía:** pérdida y reconexión de la conexión a la base en caliente,
   failover, PITR a un servidor nuevo, réplica de lectura, y latencia bajo carga.
6. **CI.** La suite PostgreSQL corre en un workflow aparte, `.github/workflows/postgres.yml`
   (servicio `postgres:17`), sin tocar `ci.yml` ni los workflows de release (BER-14).
7. **Puerta de boot.** `BootCheck` sigue consultando Jupiter al arrancar; en una ventana de
   corte hay que decidir si una réplica nueva puede fallar por depender de un tercero.

Checklist para habilitar revisiones solapadas, cuando se apruebe: readiness que valide
conexión y versión de esquema, migraciones compatibles hacia adelante y atrás durante la
ventana, reconexión de SSE aceptada y probada, decisión sobre contadores en memoria, y una
medición real de la ventana con el tráfico observado.

## 10. Diferido

Red privada en Azure (VNet, DNS, private endpoint), elección y costo del SKU con datos de
volumen, ventana de conmutación, acceso a datos o secretos reales, ensayo de PITR y de
failover, pruebas de carga y la puerta de go/no-go de BER-12. Nada de eso se ejecutó acá.
