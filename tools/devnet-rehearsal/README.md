# Ensayo de transferencia en Solana devnet (DIN-40)

Herramienta independiente de Onda para ensayar una transferencia de **0,001 SOL de prueba** (1.000.000 lamports). No modifica el ledger paper, no inicia la app y no usa Phantom, Connect, Jupiter ni xStocks. No valida firma humana de wallet, multiusuario ni ejecución del producto.

## Prueba reproducible sin red

Desde la raíz del repo, con Node 24:

```sh
cd tools/devnet-rehearsal
npm ci --ignore-scripts
npm test
```

Una vez instaladas las dependencias, los tests no necesitan red. La fixture decodifica y verifica la firma Ed25519 de la transacción de prueba, comprueba la instrucción y simula las respuestas del RPC. Los slots, firmas y balances de la fixture **no son evidencia on-chain**.

## Clave de prueba local (fondeo manual único)

El RPC ya no sirve airdrops, así que el ensayo puede usar una clave de prueba **persistente y dedicada**, creada fuera del repo y fondeada una sola vez por una persona. Nunca uses una clave con fondos reales.

1. Generá la clave en un directorio fuera del repo (o en `.devnet-keys/`, ignorado por git) con permisos 0600. Este comando solo imprime la dirección pública:

   ```sh
   mkdir -p ~/.onda && node -e 'const{Keypair}=require("@solana/web3.js");const fs=require("fs");const k=Keypair.generate();fs.writeFileSync(process.argv[1],JSON.stringify([...k.secretKey]),{mode:0o600});console.log(k.publicKey.toBase58())' ~/.onda/devnet-test-key.json
   ```

   (ejecutarlo dentro de `tools/devnet-rehearsal` tras `npm ci --ignore-scripts`; `solana-keygen new --no-bip39-passphrase -o <ruta>` también sirve).
2. Una persona abre el [faucet web de devnet](https://faucet.solana.com/), pega esa dirección, elige devnet y reclama SOL de prueba (con 1 SOL sobra). Se hace una vez; el saldo persiste.
3. Ejecutá el ensayo apuntando a la clave:

   ```sh
   DEVNET_KEYPAIR_PATH=~/.onda/devnet-test-key.json node rehearsal.mjs --live --automated
   ```

Con la variable definida el ensayo no llama a `requestAirdrop`: comprueba el genesis, lee el saldo `finalized` y, si no alcanza para 0,001 SOL más fees, se detiene e imprime la dirección a fondear. El resto no cambia: aprobación de un solo uso, firma etiquetada `automated-test-key`, recibo solo con la transacción `finalized`. La clave se rechaza si el archivo no es 0600 o si está dentro del repo sin estar ignorado por git; no se imprime en logs, eventos ni errores. Sin la variable, el comportamiento es el anterior (clave efímera).

## Ensayo del path del servidor (Go)

Desde `backend-go/`, el mismo ensayo de 0,001 SOL ejecutado con el cliente de RPC
que usa la API: arma la transferencia, firma con la clave de prueba local
(sustituto explícito del prompt de Phantom), envía, espera `finalized` y
reconcilia ambos deltas de saldo. Emite recibo solo si coinciden y nunca reenvía
ante un resultado desconocido.

```sh
cd backend-go
EXECUTION_NETWORK=devnet DEVNET_KEYPAIR_PATH=~/.onda/devnet-test-key.json \
  go run ./cmd/devnet-rehearsal
```

La clave se rechaza si no es un archivo 0600 con el formato JSON de
`solana-keygen`. Este ensayo cubre el envío, la finalidad y la reconciliación del
código que corre en el servidor; **no** cubre la ruta de Jupiter (no existe en
devnet), el prompt de Phantom ni un swap de xStock. Su versión offline corre en
`go test ./internal/onda -run TestDevnetRehearsal`.

## Intento contra devnet

```sh
node rehearsal.mjs --live --automated
```

Al 28 de noviembre de 2026, el RPC público responde **HTTP 410** al fondeo: [Solana retiró `requestAirdrop` de devnet](https://solana.com/docs/rpc/http/requestairdrop). El comando comprueba primero el genesis y luego se detiene si no puede verificar un depósito finalizado. No hay fallback a un proveedor externo, una clave persistida ni otra red. El [faucet web de Solana](https://faucet.solana.com/) indica que no lo usen agentes; el CLI de PoW que enlaza necesita un pagador con SOL de prueba para el primer reclamo.

El modo `--automated` identifica explícitamente tanto la aprobación de test como la firma automática. Sin esa opción, el ensayo exige una terminal interactiva y, después del fondeo, muestra red, activo, importe, emisor, destino, vencimiento e ID; el operador tiene 60 segundos para escribir el desafío exacto. Eso aprueba una propuesta, no demuestra identidad ni constituye una firma humana de wallet: ambos modos usan una clave de prueba generada en memoria y descartada al salir.

El único endpoint es `https://api.devnet.solana.com`, con redirects rechazados y genesis exacto `EtWTRABZaYq6iMfeYKouRu166VU2xqa1wcaWoxPkrZBG` comprobado antes de fondear y de firmar. No se aceptan endpoints, wallets ni transacciones como entrada. Cada proceso genera su propio emisor y destino; la aprobación es de un solo uso, incluso ante un envío incierto.

El CLI imprime la signature local antes de enviar y no reenvía ante un timeout. Solo genera recibo si el RPC devuelve la transacción como `finalized`, con los mismos bytes, `meta.err = null`, delta exacto del destino y débito del emisor igual al monto más fee. Si la finalidad no se observa, consultar la signature registrada en el [explorador devnet](https://explorer.solana.com/?cluster=devnet); no dar por hecho el éxito ni reintentar esa aprobación.
