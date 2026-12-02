# Reversión de PostgreSQL a SQLite: exportador con conciliación del delta (BER-15)

> Estado: **ensayado en local con datos sintéticos, sin despliegue**. Nada de esto se
> aplicó a Azure ni a datos reales. Complementa el §8 de `POSTGRES-REHEARSAL.md`: allí
> se decía que volver a SQLite después de la primera escritura en PostgreSQL «no está
> construido». Esta herramienta lo construye y fija sus límites.

## 1. Qué hace

`onda-dbexport` parte de **dos entradas que nunca modifica**: el SQLite base (la copia
tomada justo antes del corte) y PostgreSQL. Produce un **SQLite nuevo** con el estado
actual de PostgreSQL, y solo lo publica si todas las verificaciones pasan.

```bash
# desde backend-go/
go run ./cmd/onda-dbexport \
  -base /ruta/backup-previo-al-corte.sqlite \
  -target "$DATABASE_URL" \
  -out /ruta/rollback.sqlite \
  -report /ruta/rollback-report.json
```

| Flag | Efecto |
| --- | --- |
| `-base` | SQLite previo al corte. Se copia a un directorio temporal antes de abrirlo; se calcula su sha256 antes y después. |
| `-target` | DSN de PostgreSQL (por defecto `DATABASE_URL`). El informe lo muestra sin contraseña. |
| `-out` | Archivo a crear. Si existe, falla, salvo con `-replace`. Nunca puede ser el base. |
| `-replace` | Reemplaza `-out` de forma atómica (rename) solo cuando todo verificó. |
| `-report` / `-json` | Informe JSON a archivo (atómico) o a stdout. Sin filas ni secretos. |
| `-allow-live` | Omite la guarda de «PostgreSQL quieto». Solo para ensayos. |

Salida con código 1 y sin archivo ante cualquier divergencia o fallo.

## 2. Cómo concilia el delta

1. **Lectura consistente.** PostgreSQL se lee en una sola transacción `REPEATABLE READ`
   de solo lectura: todas las tablas son del mismo instante.
2. **Clasificación por tabla** contra la política de qué puede cambiar la aplicación
   después del base. Por cada tabla el informe da filas del base, de PostgreSQL y del
   resultado, y cuántas quedaron **sin cambio, actualizadas, agregadas y borradas**, más
   las columnas actualizadas.
3. **Qué es legítimo** (todo lo demás es divergencia):
   - Tablas de solo agregado, sin cambios ni borrados: `audit_log`, `oauth_clients`,
     `paper_plan_*`.
   - Columnas que pasan de NULL a un valor y luego no se tocan (*set-once*):
     `revoked_at`, `used_at`, `consumed_at`, `presented_at`, `decided_at`, `decided_by`,
     `executed_at`, `error_code`, `grant_id`. **Una revocación no puede revertirse.**
   - Columnas libres: `status` (confirmaciones y órdenes), `lease_expires_at`,
     `expires_at` (confirmaciones), `last_used_at`, `scopes` de grants.
   - Estados terminales de confirmaciones (`executed`, `rejected`, `expired`, `failed`,
     `superseded`) y de órdenes (`confirmed`, `failed`) no pueden cambiar.
   - Borrados: logout, vencimiento y limpieza de demo. Un usuario del base borrado que no
     figuraba en `demo_users` es divergencia.
4. **Divergencias que abortan** (el informe da tabla, tipo, columna y cantidad, nunca la
   fila): `immutable_column_changed`, `set_once_column_rewritten`, `base_row_missing`,
   `terminal_status_changed`, `non_demo_user_deleted`,
   `new_row_inside_base_sequence` (una fila nueva con `seq` menor o igual al máximo del
   base), `base_chain_broken` y `postgres_chain_broken`. Se reportan todas juntas.

## 3. Qué verifica antes de publicar

- `integrity_check` de SQLite sobre el base y sobre el resultado.
- **Por tabla**: conteo y digest canónico (tipo y valor; NULL distinto de `0` y de `""`) del
  base, de PostgreSQL y del resultado releído desde el archivo. Resultado y PostgreSQL
  deben coincidir en las 19 tablas; eso incluye `seq`/`rowid`, hashes, ids de sesión,
  expiraciones y flotantes de 64 bits.
- **Integridad referencial**: las 13 comprobaciones del importador, en base, PostgreSQL y
  resultado. Resultado y PostgreSQL deben coincidir; «dos pendientes por usuario» y
  «record_hash duplicado» deben dar 0. Si el delta introduce más huérfanos que el base,
  queda como advertencia (la limpieza de demo borra confirmaciones y deja su auditoría, es
  comportamiento de la aplicación), no como aborto.
- **Cadena de auditoría**: recomputo completo en el base, en PostgreSQL y en el
  resultado, y el resultado no puede tener menos filas que el base.
- **Preservación**: `seq` de PostgreSQL pasa a `rowid` tal cual, así que el orden de la
  cadena de auditoría, de las confirmaciones y de las ejecuciones es idéntico. El esquema
  SQLite se recrea desde el DDL del propio base (índice parcial `one_pending_per_user`
  incluido) y el modo de journal queda como el del base.
- **Guarda de escritores** (red de seguridad, no garantía): si el conteo o el máximo de
  `audit_log.seq` cambió mientras se exportaba, aborta. **Detener todos los escritores antes de
  exportar es obligación del operador**; la guarda solo ve escrituras de auditoría.
- El sha256 del base es el mismo al final.

## 4. Garantías de no dejar basura

El resultado se construye en `<out>.partial-<id>` y solo se renombra a `<out>` al final.
Cualquier error borra el parcial (y sus sidecars). Una segunda corrida con las mismas
entradas y `-replace` da los mismos digests y el mismo sha256 de salida; sin `-replace` se
niega a pisar un archivo existente. El único rastro posible es el directorio temporal del
base, que se borra al salir (solo quedaría ante un `kill -9`).

## 5. Procedimiento de reversión

Pre-requisitos: el SQLite base de antes del corte (verificado con el recomputo del
importador), PostgreSQL accesible y **todas las réplicas escritoras detenidas**.

1. **Decidir y congelar.** Parar la revisión que escribe en PostgreSQL (sin escritores no
   hay carrera con el snapshot). Dejar PostgreSQL intacto como evidencia.
2. **Exportar** con el comando de §1 hacia un archivo **nuevo** (no sobre el volumen en uso).
3. **Leer el informe.** Debe decir `"outcome": "exported"`, `baseUnchanged: true`, todas las
   tablas con `match: true`, `auditChain.outputValid: true` y las advertencias revisadas.
   Si hay `divergences`, **no forzar nada**: investigar (alguien tocó el base o PostgreSQL
   fuera de la aplicación) y decidir con el responsable de datos.
4. **Rehearsal del archivo**: guardar su sha256 e iniciar la revisión SQLite conocida
   apuntando a una **copia** de `rollback.sqlite` (una sola instancia, DIN-25/30: sin
   solapar revisiones sobre el mismo archivo).
5. **Conmutar** el archivo en el almacenamiento definitivo, tomar un backup nuevo y
   conservar PostgreSQL y el SQLite base sin cambios hasta terminar la observación.

### 5.1 Si además hay que revertir la 0012 (grants)

La `0012_grants` no toca el esquema: concede al rol runtime la matriz de permisos que la app
necesita. Su `.down` lee `migration_grant_audit` y devuelve **solo** lo que la migración
concedió, así que un permiso que ya existía antes queda como estaba y no hay privilegios
colgando. Con escritores detenidos:

```bash
psql "$DATABASE_URL" \
  -c "SET onda.app_role = 'onda_app'" \
  -f backend-go/internal/onda/migrations/postgres/0012_grants.down.sql
```

Después de un down, `onda-api migrate` la vuelve a aplicar completa (el down borra su fila de
`schema_migrations`). El ensayo arriba-abajo-arriba con dos roles reales corre en la suite
PostgreSQL (`pg_grants_test.go`).

**Orden con `0013_grants_quote_policy`:** primero la `0013`, después la `0012`. La `0013` escribe
su renglón en `migration_grant_audit`, la tabla que crea la `0012`, y el down de la `0012` la
borra; si se revierte al revés, el down de la `0013` no encuentra el libro y avisa con un
`NOTICE` en vez de devolver el `UPDATE` de `quote_policy`. La `0013` concede sólo el `UPDATE`
que necesita el upsert de `quote_policy`:

```bash
psql "$DATABASE_URL" \
  -c "SET onda.app_role = 'onda_app'" \
  -f backend-go/internal/onda/migrations/postgres/0013_grants_quote_policy.down.sql
```

## 6. Qué se probó (local, Docker, PostgreSQL 17, datos sintéticos)

- `TestRollbackRoundTrip`: base SQLite creado por la aplicación → import → escrituras reales
  por HTTP sobre PostgreSQL (login de usuarios del base y nuevo registro, confirmaciones
  ejecutadas y rechazadas con sus órdenes y auditoría, revocación de token MCP y de grant
  OAuth, logout) → export → la aplicación arranca sobre el SQLite resultante: inicia sesión con
  los hashes de contraseña, sirve las confirmaciones escritas en PostgreSQL, rechaza el
  token revocado, mantiene revocado el grant, verifica la cadena y sigue escribiendo.
- Fallos que deben abortar sin dejar archivos: fila del base alterada, fila de auditoría
  borrada, cadena rota en PostgreSQL y en el base, revocación revertida, estado terminal
  movido, columna monetaria alterada, fila nueva dentro de la secuencia del base, usuario real
  borrado, salida existente, salida igual al base, base con `-wal`, base corrupto o inexistente,
  contraseña del DSN (no aparece en informe ni error).
- `scripts/rehearsal-rollback.sh`: lo anterior más la CLI sobre el seed de Node con un
  delta, repetición idéntica, tres rechazos, apertura del binario `onda-api` sobre el
  resultado y la suite SQLite completa sin cambios.
- La suite completa (`go test ./... -short`) pasa con y sin `ONDA_TEST_PG_URL`.

## 7. Límites

1. **Requiere escritores detenidos.** La guarda detecta escrituras de auditoría durante la
   exportación; una escritura sin auditoría (una sesión nueva) no se detecta. Sin congelar
   los escritores, el resultado es un instante consistente pero puede quedar atrás.
2. **El base debe ser el de antes del corte** y un único archivo (sin `-wal`). Con un base
   posterior al corte o de otra base de datos, las filas diferentes abortan; no hay modo de
   «forzar».
3. **Se pierde lo que no es dato**: SSE, límites de tasa y estado en memoria son por
   proceso y no se reconcilian (ver §9 de `POSTGRES-REHEARSAL.md`). Las sesiones y tokens
   vigentes se conservan; las que PostgreSQL ya borró no vuelven.
4. **Política de columnas declarada en código.** Una columna nueva que la aplicación empiece
   a modificar después del base figurará como divergencia hasta agregarla a `exportPolicies`
   (falla cerrado, no abierto). Migraciones de esquema futuras de PostgreSQL requieren
   revisar la herramienta junto con ellas.
5. **Memoria.** Cada tabla se carga completa (dos veces: base y PostgreSQL). Alcanza para el
   volumen del ensayo (cientos de miles de filas); no está dimensionado para bases mucho
   mayores y no se midió con datos reales.
6. **No se probó**: tamaño real, tiempo de ventana con datos de producción, exportación con
   escritores vivos bajo carga, PITR ni failover. El tiempo de ensayo es de laboratorio, no un
   RTO.
7. **No hay merge de dos historias.** Si el SQLite base siguió recibiendo escrituras después
   del corte, la exportación aborta; reconciliar dos escritores es un problema distinto que
   esta herramienta no resuelve.
8. **`BootCheck` sigue consultando Jupiter** al arrancar el binario; el ensayo verifica
   que el binario abre y sirve el archivo, no ese arranque con red.
