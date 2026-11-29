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

## Ensayo local con fixtures

```sh
pnpm install --frozen-lockfile
pnpm --filter web build
WEB_DIST="$(pwd)/apps/web/dist"
cd backend-go
SERVE_WEB=true WEB_DIST="$WEB_DIST" PAPER_PLAN_ENABLED=true \
  PAPER_PLAN_FIXTURE_LISTEN=127.0.0.1:18772 \
  go test ./internal/onda -run '^TestPaperPlanBrowserHost$' -v -timeout 0
```

En `http://127.0.0.1:18772` creá una cuenta sintética, creá la paper wallet y cargá 100 USDC paper. En **Plan y actividad mensual**, guardá un objetivo de 10 USD en SPYx y un tope de 10% para SPYx. Pedí 15 USD de SPYx (bloqueado) y luego 5 USD (permitido). Deslizá para confirmar; el recibo y el informe deben mostrar una compra paper de 5 USD con comisión desconocida. El proceso de ensayo usa SQLite en memoria y fixtures para quotes, precios, slots y simulaciones; no consulta proveedores reales. Cortalo con Ctrl+C. Con el flag apagado, repetí login: ni el panel ni las rutas se habilitan.

Próximo paso de MCP: diseñar un scope nuevo `read:paper-plan` con consentimiento explícito (no ampliar `read:portfolio` en tokens existentes), agregar una tool versionada de solo lectura detrás de un opt-in y comprobar compatibilidad con el listado actual de siete tools.
