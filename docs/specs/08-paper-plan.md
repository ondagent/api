# Plan paper y actividad mensual

DIN-49 / DIN-50. Primer flujo de ensayo local, en Go y web. No es asesoramiento ni está desplegado. No toca DIN-48 ni agrega una vía para firmar o enviar transacciones reales.

## Plan y control de propuestas

- `PAPER_PLAN_ENABLED=true` habilita la capacidad solo en Go, con `EXECUTION_MODE=paper` y `EXECUTION_ENABLED=false`. La web la reconoce por `paperPlanVersion: 1` en login o `GET /api/v1/me`. Sin capacidad no monta el panel ni llama sus rutas; Node no cambia. Se excluyen sesiones demo efímeras. Usar **un solo proceso Go y una base aislada**; no compartir la base con réplicas, Node ni alternar el flag con propuestas pendientes.
- `GET /api/v1/paper-plan` lista los símbolos del registry y devuelve el plan actual o `null`. `POST` requiere sesión y CSRF; recibe `expectedRevision` (0 al crear), `monthlyUsd` (string positivo de hasta dos decimales y siete dígitos enteros), `targetSymbol` y `cap` (`null` o `{symbol,bps}` de 0 a 10000). Guarda una nueva revisión con vigencia inmediata UTC. Una edición desde una revisión anterior devuelve 409.
- **Objetivo:** compras brutas del activo elegido, valuadas por el débito USDC del fill (USDC paper a par). No es un débito programado ni un límite. **Tope:** máximo peso del activo elegido tras aplicar los dos lados de la cotización al ledger. El denominador suma USDC paper a par y todas las posiciones paper restantes valuadas en USD. La comparación usa unidades atómicas y aritmética racional; el porcentaje se muestra redondeado hacia arriba a un punto básico. No se usan saldos de la agent wallet ni balances conectados.
- Con tope, cada posición no nula resultante necesita un precio positivo de Jupiter Price v3, sin cache, con `blockId` a no más de 150 slots del `getSlot` de Solana y no posterior a ese slot. Si falta una marca, hay un par de asientos incompleto, el saldo es insuficiente o vence la cotización, la operación no se autoriza. La dispersión de slots es un criterio de recencia, no una garantía de precio. Sin tope se valida el saldo y la quote pero no se piden precios para una concentración que no se va a controlar.
- Web y MCP pasan por el mismo gate de propuesta. Web pide un `requestId` nuevo por intento; una repetición que ya creó una tarjeta no crea otra. MCP deduplica por `quoteId` y no tiene autoridad de aprobación. El tope bloquea antes de reemplazar una propuesta anterior. La firma web exige que siga vigente la revisión original, vuelve a consultar el saldo y, si hay tope, los precios. Se aplica el menor vencimiento entre quote y gate. Los dos asientos, la ejecución simulada y el estado ejecutado se persisten juntos. No hay scheduler de propuestas.

## Informe

`GET /api/v1/paper-plan/month?month=AAAA-MM` requiere sesión y usa un intervalo UTC desde el inicio del mes inclusive hasta el siguiente inicio exclusivo. Identifica compras y ventas paper conciliadas por confirmación, dos asientos y resultado persistido de la ejecución. Excluye depósitos, propuestas y fallos. Si no se puede conciliar un fill, el informe lo cuenta por separado y no afirma cumplimiento.

Para cada revisión que estuvo vigente se compara lo gastado en su activo objetivo durante su vigencia con su objetivo mensual completo (sin prorratearlo ni sumar objetivos entre revisiones). Una revisión posterior no se aplica hacia atrás. El mes en curso todavía puede cambiar; compras y ventas son actividad, no rentabilidad, costo fiscal ni dinero real.

Se suman por separado el USDC debitado por compras, el USDC acreditado por ventas y las comisiones **registradas** (`fee_lamports`, expresadas en SOL en web, sin inventar una conversión USD). Si falta una comisión o la conciliación es incompleta, el costo total es desconocido. Un subtotal conocido no se muestra como total. El simulador paper actual no escribe comisiones por defecto.

## Pantalla de plan (DIN-51)

La web sirve la misma capacidad en una ruta propia, sin pasar por el chat: `/plan`. La barra lateral lleva ahí con "Plan y actividad mensual"; desde el chat no se abre ningún modal. La ruta existe en cualquier servidor, pero solo renderiza la pantalla real cuando `/api/v1/me` o el login devuelven `paperPlanVersion: 1`. Con Node, o con el flag apagado, muestra un aviso de que esa versión no incluye el plan y no llama ninguna ruta de `/paper-plan`.

- **Resumen:** objetivo, activo, tope (o "sin tope"), vigencia UTC y número de revisión del usuario. El número es ordinal por usuario, no el id interno de la fila.
- **Alta y edición:** el mismo formulario hace las dos cosas. Importe y porcentaje aceptan coma o punto decimal en la UI y se envían con punto. El activo objetivo y el activo con tope se eligen de la lista del registry.
- **Historial:** tabla con la vigencia UTC de cada revisión, objetivo, tope y la marca de la revisión actual, más la regla de que los objetivos no se prorratean ni se suman.
- **Informe:** el mismo `GET /month` de la fase 1, con selector mes+año (`input type=month` no se puede tipear en Chromium con locale es, así que son dos controles explícitos). Conserva el estado "desconocido" cuando falta alguna comisión y no presenta la actividad como rentabilidad.
- **Errores en lenguaje llano:** `PLAN_CHANGED`, `PLAN_DATA_UNAVAILABLE`, `PLAN_EDIT_CONFLICT`, `PLAN_INVALID`, `PLAN_MONTH_INVALID` y `PLAN_CAP_EXCEEDED` se traducen ES/EN antes de mostrarse. Un usuario en inglés nunca ve el mensaje crudo en español del servidor; si no hay traducción, recibe una frase genérica.

### Escrituras idempotentes y nuevo endpoint

- `POST /api/v1/paper-plan` acepta `requestId` opcional (20 a 80 caracteres de `[A-Za-z0-9_-]`). La pantalla genera uno por intento, lo reutiliza si la respuesta se pierde y lo descarta al confirmarse el guardado. El servidor guarda `(user_id, request_id) → revision_id` en `paper_plan_requests` dentro de la misma transacción que la revisión, así que un reintento devuelve la misma revisión en lugar de duplicarla o de responder 409.
- El replay solo se sirve si esa revisión sigue siendo la actual: si el plan ya avanzó, el reintento responde 409 `PLAN_EDIT_CONFLICT` en vez de resucitar un plan viejo como si se hubiera guardado.
- `GET /api/v1/paper-plan/revisions` devuelve hasta 50 revisiones propias, de la más nueva a la más vieja, con `current` en la primera. Auth por sesión, alcance por usuario, sin parámetros de otro usuario.

### Migración de tablas en un volumen SMB

Las tablas del plan se crean solo al arrancar con `PAPER_PLAN_ENABLED=true`, nunca con el flag apagado: `paper_plan_revisions`, `paper_plan_proposals` y `paper_plan_requests`, más los índices `paper_plan_user_history`, `paper_ledger_user_month` y `paper_plan_execution_order`. Qué pasa exactamente la primera vez que se prende, sobre el volumen compartido de Container Apps:

1. El arranque ejecuta el bloque DDL completo con `CREATE ... IF NOT EXISTS`, dentro del mismo proceso que ya abrió la base con `busy_timeout` y `SQLITE_BOOT_BUDGET_MS`.
2. Cada sentencia es su propia escritura. Si el volumen rechaza la escritura porque otro proceso mantiene el lock (el caso conocido de Azure Files con SQLite, DIN-30), se reintenta con espera creciente hasta agotar el presupuesto de arranque. Agotado el presupuesto, el proceso **no arranca**: falla cerrado con `Database busy ...`, en vez de servir con las tablas a medio crear.
3. Si el proceso muere a mitad del bloque, las sentencias ya aplicadas quedan y la siguiente ejecución completa el resto, porque todas son idempotentes.
4. La sentencia más costosa es el índice sobre `paper_ledger(user_id, created_at)`: recorre el ledger existente. Con un ledger grande, ese primer arranque hace más E/S que los demás.
5. Todo esto está verificado **solo** contra SQLite en memoria y archivos locales en la suite y el ensayo. Sobre un volumen SMB real, con el archivo tomado por otra revisión, no se probó. Antes de prender el flag en un despliegue: ensayar con una copia del volumen, una sola revisión activa y el cambio de revisiones ordenado de siempre (desactivar la vieja antes de activar la nueva).

## Aportes programados y desvío (DIN-52)

Un aporte recurrente es **una expectativa registrada, no una orden**. La revisión del plan guarda `contributionDay` (1 a 28; `0` o ausente significa sin aportes). Cuando ese día llega, el servidor escribe una fila en `paper_plan_offers` para el período UTC: monto igual al objetivo de la revisión vigente y fecha de vencimiento en ese día (recortado al último día del mes si hiciera falta). Nada más: el barrido **no cotiza, no crea propuestas, no toca el ledger y no llama a ningún proveedor**.

- **Cuándo se materializa.** Al arrancar con el flag prendido, cada 5 minutos, y en el mismo request que guarda un plan cuyo día ya llegó. Las tres vías son idempotentes por `UNIQUE(user_id, period)`, así que la expectativa aparece apenas corresponde y nunca se duplica.
- **Sobrevive al reinicio.** No hay estado en memoria: el barrido relee el plan vigente y los períodos guardados, y el arranque reconstruye solo lo que falte. Un proceso que reinicia a mitad de mes vuelve a marcar como pendiente lo que el ledger todavía no cubre.
- **Cómo se vuelve propuesta.** `POST /api/v1/paper-plan/offers/{id}/prepare` solo acepta un aporte en estado `due`. Cotiza y crea la confirmación por el mismo `CreateConfirmation` que cualquier otra propuesta, así que el tope de concentración, la revisión vigente y el vencimiento se aplican igual. Si ya existe una propuesta pendiente para ese aporte, devuelve la misma en vez de cotizar de nuevo (`requestId` `offer-<id>`), y la pantalla manda a `/confirm/{id}` para firmar.
- **Falla cerrado y deja el pendiente visible.** Sin precio vigente, sin wallet, con saldo insuficiente o con la cotización vencida, `prepare` responde `PLAN_DATA_UNAVAILABLE` o `QUOTE_EXPIRED` y el aporte sigue en `due`: no se saltea ni se marca cubierto. Un aporte que todavía no venció responde 409 `PLAN_OFFER_NOT_DUE`.
- **Estados.** `covered` cuando las compras conciliadas del período alcanzan el monto; `unverified` si hay movimientos sin conciliar; `upcoming` antes de la fecha; `due` en el resto. El monto comprado sale del mismo informe mensual, con la misma regla de conciliación.
- **Desvío.** El informe agrega `shortfallUsd` por revisión: cuánto falta para el objetivo mensual, en unidades exactas, o `null` cuando hay movimientos sin conciliar. La pantalla lo dice en lenguaje llano ("Faltan US$ X para el objetivo del mes") y nunca presenta lo no atribuido como cumplido.

Un aporte vencido que nadie prepara sigue pendiente y se ve en `/plan`; no se ejecuta, no se descarta y no se reintenta solo.

## Ensayo local con fixtures

```sh
# Desde ondagent/api, con un dist compatible ya generado por ondagent/web.
WEB_DIST=/ruta/absoluta/al/dist
cd backend-go
SERVE_WEB=true WEB_DIST="$WEB_DIST" PAPER_PLAN_ENABLED=true \
  PAPER_PLAN_FIXTURE_LISTEN=127.0.0.1:18772 \
  go test ./internal/onda -run '^TestPaperPlanBrowserHost$' -v -timeout 0
```

En `http://127.0.0.1:18772` creá una cuenta sintética, creá la paper wallet y cargá 100 USDC paper. Abrí **Plan y actividad mensual** (va a `/plan`), guardá un objetivo de 10 USD en SPYx con tope de 18% y editá el objetivo a 20 USD: el historial debe mostrar dos revisiones con su vigencia UTC. Pedí 24 USD de SPYx (bloqueado por el tope) y luego 5 USD (permitido). Deslizá para confirmar; el recibo y el informe de `/plan` deben mostrar la compra paper con comisión desconocida. El proceso de ensayo usa SQLite en memoria y fixtures para quotes, precios, slots y simulaciones; no consulta proveedores reales. Cortalo con Ctrl+C. Con el flag apagado, repetí login: ni el panel ni las rutas se habilitan.

Próximo paso de MCP: diseñar un scope nuevo `read:paper-plan` con consentimiento explícito (no ampliar `read:portfolio` en tokens existentes), agregar una tool versionada de solo lectura detrás de un opt-in y comprobar compatibilidad con el listado actual de siete tools.
