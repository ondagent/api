# Alertas de aplicación y probes de operación (v0.22.0)

Las alertas de plataforma de infraestructura cubren el despliegue: 5xx y
revisiones unhealthy. Este documento cubre lo que sólo sabe la base: las tres
señales del runbook que no se ven desde Azure.

## Las tres alertas

| Alerta | Qué cuenta | Umbral | Por qué ese umbral |
|---|---|---|---|
| `stuck_executions` | Confirmaciones en `executing` cuyo lease venció hace más de un minuto | ≥ 1 | El reconciliador corre cada 15 s y resuelve por firma. Una que sigue trabada significa que una transacción real puede haberse movido sin registrarse. El minuto de gracia evita alertar por un submit normal. |
| `delivery_failures` | Confirmaciones fallidas **después** de que pudo existir una firma (`MIN_OUT_NOT_MET`, `CHAIN_TX_FAILED`, `CHAIN_SUBMIT_FAILED`, `CHAIN_SIGNATURE_MISMATCH`, `CHAIN_SIGNATURE_LOST`, `SIGNED_TRANSACTION_*`) en los últimos 15 minutos | ≥ 3 | Una es ruido de mercado o de red; tres en quince minutos es un problema sistemático. |
| `policy_failures` | `TX_POLICY_VIOLATION` o `POLICY_UNAVAILABLE` en los últimos 15 minutos | ≥ 1 | Una violación significa que una transacción a punto de firmarse movía fondos que la cotización no describía: se reporta desde la primera. `POLICY_UNAVAILABLE` es el camino que falla cerrado; si aparece, la política no pudo leer el cluster. |

Una señal ilegible (una consulta que falla) **no** se reporta como "todo bien":
el estado pasa a `unavailable` con la alerta `ops_query` en `firing`.

## Cómo se publican

- **Log estructurado.** Cada cambio de estado emite una línea JSON con
  `event:"ops_alert"`, `alert`, `state` (`firing`/`ok`), `count`, `threshold`,
  `windowMinutes`, `detail` y `at`. Sólo en la transición: una alerta que sigue
  encendida no repite la línea. Lo evalúa el sweeper cada 60 s, sin depender de
  que alguien consulte el endpoint.
- **Métricas.** `GET /api/v1/ops/metrics` sirve texto Prometheus:
  `onda_alert_firing{alert,window_minutes,threshold}` y `onda_alert_count{alert}`.
  Sin cliente ni dependencia nueva.
- **JSON.** `GET /api/v1/ops/alerts` devuelve la evaluación del momento
  (`status: ok|alert|unavailable` y las tres alertas con su cuenta).

## Acceso

Las dos rutas existen **sólo** si `ONDA_OPS_TOKEN` está definida; sin ella no se
registran y responden 404. Con ella, exigen el header `x-onda-ops-token`; un
token ausente o distinto responde `401 OPS_UNAUTHORIZED`. Nunca usan sesión de
usuario: son probes de operador, no de cliente.

El contenido es sólo agregados: conteos y umbrales. No se publica ningún id de
usuario, dirección, firma ni monto. La comparación del token es en tiempo
constante y cada llamada se cuenta por origen (60 por minuto) para que el probe
no se pueda adivinar por fuerza bruta.

Una evaluación cuesta un `COUNT` sobre `confirmations`, así que las llamadas
dentro de la misma ventana de 30 segundos comparten el resultado: el sweeper
calcula cada minuto y un scraper que consulta cada pocos segundos no suma
consultas.

## Lo que no cubren

- Gasto real por día contra el tope: se lee en `GET /api/v1/me/limits` por
  usuario y no hay todavía un agregado de plataforma.
- Errores de arranque: los cubre la alerta de revisión unhealthy de infra.
