# 02 — Swaps y xStocks

## Objetivo

Definir cómo se ejecuta un swap USDC → xStock, con qué proveedor, bajo qué reglas de quote y slippage, y sobre qué token registry cerrado.

## Alcance

- Comparación Phantom MCP `buy` vs Jupiter Swap API v2 y elección por fase.
- Token registry inicial: USDC, SPYx, AAPLx, NVDAx (Solana mainnet).
- Reglas de quote, slippage y minimum-out para la propuesta que ve el usuario.

## Fuera de alcance

- Ventas (xStock → USDC): mismo mecanismo inverso, se especifica cuando entre al alcance.
- Tokens fuera del registry: el agente no cotiza ni ejecuta nada que no esté en la tabla.
- Market making, liquidez propia, órdenes límite.

## Detalle

### Proveedores de ejecución comparados

| Eje | Phantom MCP `buy` | Jupiter Swap API v2 |
|---|---|---|
| Routing | Phantom routing, swaps fee-free (según Phantom) | Aggregator propio (`metis`), multi-DEX (p. ej. Byreal en rutas xStock) |
| Fees | Sin fee de swap de Phantom; aplican network fees | Sin fee de Jupiter en la quote base; `feeBps`/platform fee solo si configuramos fee account propio. Network fees aparte |
| Signing | Firma Phantom vía KMS con policies; nuestro backend nunca toca la transacción | `/order` devuelve la transacción lista para firmar: **la firma la hace la agent wallet vía Phantom MCP `solana_send`** (en fase 2, el usuario vía Phantom Connect) |
| Control | Bajo: una tool opaca, simulation-first disponible vía `simulate` | Alto: `/build` devuelve instructions componibles, amounts y route plan inspeccionables |
| Quote para el gate | `simulate` antes de `buy`; la tool `price` de Phantom no sirve: devuelve `Token not found` para xStocks y para el USDC de Solana (probado en DIN-4) | `/order` con `taker` devuelve `outAmount`, `otherAmountThreshold`, `priceImpactPct` y route plan exactos, y es la fuente de precios |
| Integración demo | Nativa con la agent wallet del MCP, pero `buy` no rutea en devnet (HTTP 400, probado en DIN-4) y su control de slippage es opaco: **no acepta minimum-out explícito** | Sin fondeo alcanza para cotizar y simular end-to-end; con el flag prendido, su transacción es la que se ejecuta |

**Decisión (cerrada): Jupiter ejecuta; Phantom `buy` nunca ejecuta.** El path primario de quote, armado **y ejecución** es **Jupiter `/order` con `taker` = agent wallet**. Con el flag de ejecución encendido, la demo ejecuta la transacción construida por Jupiter: la firma la agent wallet vía Phantom MCP `solana_send` ahora, y el usuario vía Phantom Connect en fase 2. Así, el minimum-out que el usuario confirma (`otherAmountThreshold`) ata al ejecutor real, porque el ejecutor es quien construyó la transacción. **Phantom `buy` queda demovido a comparación de quote solamente**: puede cotizarse en paralelo para mostrar diferencias, pero nunca firma ni envía la operación del gate. Sin flag de ejecución (Track A), la demo llega hasta la simulación especificada en [01-wallet.md](01-wallet.md) y acredita un monto simulado a quote. En fase 2 esta decisión no se reabre en su fondo — Jupiter sigue siendo el ejecutor — ; solo cambia quién firma (Connect).

### Reconciliación post-fill (obligatoria con flag prendido)

Toda ejecución real se reconcilia antes de darse por buena:

1. Al confirmarse la transacción (finalidad según [04-confirmation-gate.md](04-confirmation-gate.md)), el backend lee el `actualOutAtomic` real de la ejecución.
2. Se verifica **`actualOutAtomic >= minOutAtomic`** contra el minimum-out que el usuario confirmó.
3. Si no se cumple, o si `actualOutAtomic` no puede leerse: error visible para el usuario, entrada de audit con `errorCode: MIN_OUT_NOT_MET` (o el motivo de lectura), y la operación **no** se reporta como éxito aunque la transacción exista on-chain. El copy exacto vive en [04-confirmation-gate.md](04-confirmation-gate.md).
4. Post-ejecución, `actualOutAtomic` **deja de ser nullable**: una execution en estado final siempre tiene su valor real o un error registrado que explica por qué no se pudo leer ([05-backend-api.md](05-backend-api.md)).

### Token registry (Solana mainnet)

Verificado contra la token API de Jupiter (`api.jup.ag/tokens/v2/search`, flag `isVerified`, tag `xstocks`) el 2026-11-26. Aun verificado, **re-confirmar mint y decimals contra Jupiter antes del primer swap real** — es el TODO-verify permanente de esta tabla, porque un mint equivocado compra un token falso con el mismo símbolo (existen decenas de imitaciones `*pump`). Ese paso manual convive con el chequeo automático de abajo: el TODO-verify es el paso humano previo al primer swap real; el chequeo automático es el mecanismo continuo.

| Símbolo | Nombre | Mint | Decimals | Notas |
|---|---|---|---|---|
| USDC | USD Coin (Circle, Solana) | `EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v` | 6 | Mint canónico ampliamente conocido; TODO-verify igual que el resto |
| SPYx | SP500 xStock | `XsoCS1TfEyfFhfvj8EtZ528L3CaKBDBRqRapnBbDF2W` | 8 | Token-2022, tag `xstocks`, verificado en Jupiter 2026-11-26 |
| AAPLx | Apple xStock | `XsbEhLAtcf6HdfpFZ5xEMdqW8nfAvcsP5bdudRLJzJp` | 8 | Token-2022, tag `xstocks`, verificado en Jupiter 2026-11-26 |
| NVDAx | NVIDIA xStock | `Xsc9qvGR1efVDFGLrVsmkzv3qi45LTBjeUKSPmx9qEh` | 8 | Token-2022, tag `xstocks`, verificado en Jupiter 2026-11-26 |

Reglas del registry: es una allowlist cerrada en config versionada en el repo (no en el prompt, **sin override por env**: cambiar un mint exige PR, sin excepción); agregar un token exige PR con mint verificado en dos fuentes (Jupiter verified + sitio del issuer xStocks/Backed). Emisores del ecosistema a considerar a futuro: xStocks, Backed, Ondo, PreStocks, Tessera.

**Integridad del registry (mecanismo, no promesa):** al boot del backend — y en CI cuando exista — un chequeo automático re-verifica cada mint del registry contra la lista verificada de Jupiter y contra la fuente del issuer. **Falla cerrado cuando Jupiter contesta que un mint no está verificado**: el backend no cotiza ningún activo y registra el motivo. Un proveedor que **no contesta** (429, timeout, DNS) no es un veredicto sobre el mint y desde BER-40 no impide arrancar: se registra el aviso y el servicio sirve igual, porque una revisión candidata no puede depender de que un tercero esté disponible; `ONDA_BOOT_CHECK=strict` restituye el comportamiento anterior para quien lo quiera. En modo paper el chequeo no corre en absoluto: no hay red en ese modo y los mints están fijados en código. La aceptación "imposible por construcción" significa exactamente esto: config versionada en el repo como única fuente, sin override por env, más el chequeo de boot que la contrasta contra las dos fuentes externas. Los mints son Token-2022; las extensiones concretas de cada mint y su paridad Jupiter/Phantom quedan registradas tal como se verificaron en DIN-4, sin inventar extensiones no observadas.

### Quote, slippage y minimum-out

1. Toda propuesta del gate nace de una quote fresca de Jupiter `/order` (Phantom `simulate`/`buy` solo como comparación opcional, nunca como fuente del gate): input USDC exacto (ExactIn), output estimado, `priceImpactPct` y expiración de quote de 30 segundos. La quote se persiste server-side al cotizar ([05-backend-api.md](05-backend-api.md)).
2. **Slippage: 50 bps (0,5%) por defecto, configurado solo por política del backend** (rango permitido 10–100 bps). Ni el LLM ni la propuesta del modelo eligen slippage; ningún parámetro por propuesta lo modifica. La tarjeta del gate muestra los bps y el **minimum-out** (`otherAmountThreshold`): "recibís al menos X SPYx" ([04-confirmation-gate.md](04-confirmation-gate.md)). En Track A estas reglas atan lo que muestra la propuesta y el monto simulado a quote que se acredita: no hay acreditación si la simulación no respeta el minimum-out.
3. **Price impact con techo duro:** si `priceImpactPct` supera **3% en valor absoluto, la propuesta se rechaza** antes del gate y el agente explica que el precio se mueve demasiado con ese monto (esto importa fuera de horario US, cuando la liquidez de xStocks es fina). Entre 1% y 3%, la propuesta se marca con advertencia visible y el agente debe decirlo en el chat antes del gate.
4. Si entre la confirmación y la ejecución la quote venció o el output cae por debajo del minimum-out, **no se ejecuta**: la confirmation pasa a `expired` y cualquier nuevo intento exige una quote nueva y una confirmation nueva ([04-confirmation-gate.md](04-confirmation-gate.md)).
5. Montos en unidades atómicas siempre enteros (USDC ×10⁶, xStocks ×10⁸); la conversión vive en una sola función del backend, testeada.

### Paper es simulado, y lo dice

Una operación paper **no toca la cadena y tampoco a Jupiter**: la cotización sale de un fixture local de precios de referencia, la ejecución acredita el monto cotizado en el ledger paper y no hay firma, transacción ni RPC. Como no hay swap real detrás, la respuesta lo declara en vez de dejarlo implícito: `POST /api/v1/quotes`, la tarjeta de `POST /api/v1/chat/message`, `GET /api/v1/confirmations/{id}` y la respuesta de `confirm` en modo paper publican `simulated: true` junto a `mode:"paper"` (y `execution.simulationMode` cuando ya ejecutó). Con `mode:"real"` el campo es `false` y el flujo exige firma.

**Cómo se cotiza en paper (BER-40):** el backend reemplaza el transporte de upstream por uno local cuando la ejecución está apagada y nadie inyectó otro transporte, así que `/order`, `/price` y los precios del portafolio se responden desde una tabla fija en `simulated.go`: USDC 1, SOL 150, SPYx 700, AAPLx 280, NVDAx 190. Son **precios de referencia del modo simulado, no datos de mercado**, y se mantienen estables para que una posición paper valga lo mismo antes y después de un reinicio. La orden que se arma lleva `priceImpactPct:"0"`, `otherAmountThreshold` con el slippage de siempre y **ninguna transacción**, porque no hay nada que firmar. La ejecución paper, entonces, no simula nada: acredita `quoted_out_atomic` y lo registra con `simulationMode:"fixtures"`; si una quote llegara sin monto, falla cerrada (`NO_TRANSACTION`) en vez de acreditar cero. El camino real sigue cotizando contra Jupiter y sigue pasando la política de transacción ([11-swap-policy.md](11-swap-policy.md)): esa política juzga transacciones, y en paper no hay ninguna. Un transporte inyectado (tests, replay del contrato) sigue mandando, así que los fixtures históricos no cambian de comportamiento.

**Qué publica la quote en paper.** `POST /api/v1/quotes` suma `pricing: {source:"fixtures", reference, pair, inputPriceUsd, outputPriceUsd}`: el precio de referencia que el backend aplicó a cada lado del par y la aclaración de que no son datos de mercado. El producto muestra lo que el backend usó en vez de inventar un precio. En modo real el campo no aparece, porque ahí el precio es de Jupiter y se publica como impacto y ruta (`priceImpactPct`, plan de ruta), no como precio puntual por activo.

**El swap paper pasa la misma política, con deltas de referencia.** El gate no confirma nada sin verdict, así que el camino paper no puede saltearlo: la confirmación paper se juzga con la misma función que el camino real (`applySwapDeltaChecks`), alimentada con los deltas que salen de los precios de referencia y de la cuenta paper del usuario. El verdict se publica con el mismo shape (`verdict`, `programs`, `reasons`, `balanceDeltas`, `simulatedAt`) más `simulated:true` y `priceSource`, se guarda en `quote_policy` como uno real, y una confirmation paper no se acredita si su verdict no es `ok`. Si no puede evaluar —sin monto, sin precio de referencia, sin saldo legible— el verdict es **`unavailable`** con su razón: «no pude evaluar» nunca se publica como `ok`. `planCheck` corre el mismo criterio sobre el tope diario y la propiedad de la wallet, desde los mismos precios, sin contar dos veces la reserva de la propia confirmation.

**Las rutas que necesitan la cadena no fingen que la tienen.** Con el transporte simulado el backend no consulta RPC, así que dos lecturas que sí lo necesitan contestan un estado informativo y estable, no una caída:

| Ruta | Respuesta en modo simulado | Código | Mensaje |
| --- | --- | --- | --- |
| `GET /api/v1/connected-wallet/balances` | `503` | `SIMULATED_NO_CHAIN` | «No puedo leer los saldos on-chain de esta dirección: el modo paper no consulta la cadena, así que este dato requiere ejecución habilitada» |
| `GET /api/v1/wallets/{id}/balances` | `503` | `SIMULATED_NO_CHAIN` | «No puedo leer los saldos on-chain de esta wallet: el modo paper no consulta la cadena, así que este dato requiere ejecución habilitada» |
| `GET /api/v1/portfolio` | `200` | — | sus precios son fixtures: `priceSource:"fixtures"` y `real:{available:false, reason:"simulated"}` en vez del error de RPC |

El código es distinto de `RPC_UNAVAILABLE` a propósito: el primero dice que el modo no consulta la cadena —un hecho estable, que la UI pinta como estado— y el segundo que el proveedor no contestó, que es una falla transitoria. El rechazo del transporte simulado es un error tipado, así que ninguna de estas rutas entra en reintentos ni en el fallback de RPC antes de responder.

**El modo simulado no se puede pedir.** Se decide una sola vez, al construir la app, y sólo con configuración de arranque: ejecución apagada **y** ningún transporte inyectado. Nada que venga de un request, de una quote, de un header o de la base lo activa; el único cambio posterior del upstream es el cliente HTTP con timeout del plan, que sólo puede apagarlo. De ahí la asimetría que importa: **sólo el transporte simulado puede acreditar sin transacción**. Con ejecución encendida o con un upstream real, una quote que llegue sin transacción devuelve `NO_TRANSACTION` y no escribe ninguna fila del ledger, que es la garantía de siempre («no se acredita sin transacción firmada») y sigue cubierta en ambos caminos.

Esto fija una decisión de producto: **el swap paper se queda simulado con fixtures**. No hay RPC mainnet con clave en este camino y no lo va a haber por debajo de la mesa; sin un RPC mainnet el swap real no cotiza desde el clúster devnet, y fingir lo contrario sería mostrar un precio que no se puede ejecutar. Habilitar el swap real es un cambio de configuración explícito (`EXECUTION_ENABLED` + RPC de ejecución), no un efecto colateral de este flag.

### Elegibilidad xStocks (punto de enforcement)

El backend **se niega a cotizar** un activo no elegible: el enforcement es en tiempo de quote, no en el confirm. Si la elegibilidad verificada ([06-roadmap-risks.md](06-roadmap-risks.md)) marca un activo o una jurisdicción como no elegible, `quote_swap` devuelve el error tipado de compliance y el agente lo explica con el flujo de [03-agent-flows.md](03-agent-flows.md); nunca llega a existir una confirmation para ese activo. Mientras la elegibilidad de Argentina siga UNVERIFIED, la demo opera interna y este enforcement se aplica en cuanto exista una determinación registrada.

## Criterios de aceptación

- [x] Fase 0: quotes reales USDC → SPYx/AAPLx/NVDAx por Jupiter `/order` con route plan no vacío para 1 USD. **Cumplido — evidencia DIN-4 (cerrada Done): quotes mainnet con `taker` = agent wallet y simulación sin fondeo; firma probada en devnet (ver [01-wallet.md](01-wallet.md)).**
- [ ] Con el flag de ejecución encendido, el primer swap real de la demo ejecuta la transacción de Jupiter (firma vía Phantom MCP `solana_send`), nunca Phantom `buy`, y la simulation previa queda registrada en el audit log.
- [ ] Ninguna ejecución ocurre con quote vencida ni por debajo del minimum-out mostrado al usuario; toda ejecución real pasa la reconciliación `actualOutAtomic >= minOutAtomic` o termina en error visible con audit.
- [ ] Una propuesta con price impact mayor a 3% en valor absoluto se rechaza antes del gate; entre 1% y 3% muestra advertencia (test).
- [ ] El slippage aplicado proviene solo de la política del backend; no existe parámetro de tool ni de propuesta que lo modifique (test).
- [ ] El registry es la única fuente de mints: cambiar un mint sin PR es imposible por construcción (config versionada, sin override por env) y el chequeo de boot/CI falla cerrado ante cualquier mint que no verifique en las dos fuentes (test).

## Preguntas abiertas

- Q5 cerrada y extendida por esta revisión: Phantom `buy` es opaco en slippage, no rutea en devnet y **ya no es ejecutor en ningún modo**; Jupiter cotiza, simula, ejecuta y reconcilia. Resolución completa en [06-roadmap-risks.md](06-roadmap-risks.md), Q5.
