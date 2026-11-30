package onda

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

// devnet_rehearsal.go is the devnet rehearsal of the server side of the signed
// execution path: it builds a transfer, takes a signature (a local test key
// stands in for Phantom), submits it through the same Chain client production
// uses, waits for finality and reconciles the balances. It proves the submit,
// finality and receipt code; it does not prove the Jupiter route, the Phantom
// prompt or a token swap, none of which exist on devnet.

const (
	// RehearsalLamports is the standard rehearsal transfer: 0.001 SOL.
	RehearsalLamports = 1_000_000
	// RehearsalMinBalance is the transfer plus room for the fee.
	RehearsalMinBalance = RehearsalLamports + 100_000
	// RehearsalKeyEnv points at the funding key (solana-keygen JSON, 0600).
	RehearsalKeyEnv = "DEVNET_KEYPAIR_PATH"
)

// LoadRehearsalKey reads a solana-keygen JSON keypair. It refuses a key that is
// group/world readable and never prints the secret.
func LoadRehearsalKey(path string) (ed25519.PrivateKey, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("%s vacío", RehearsalKeyEnv)
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("no puedo leer la clave: %w", err)
	}
	if info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("la clave debe ser un archivo con permisos 0600")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("no puedo leer la clave: %w", err)
	}
	var secret []byte
	if err := json.Unmarshal(raw, &secret); err != nil || len(secret) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("clave inválida: se espera un arreglo JSON de 64 bytes (formato solana-keygen)")
	}
	return ed25519.PrivateKey(secret), nil
}

// RehearsalResult is the receipt the rehearsal prints. It is produced only from
// a finalized transaction.
type RehearsalResult struct {
	Chain          string `json:"chain"`
	Genesis        string `json:"genesis"`
	Sender         string `json:"sender"`
	Recipient      string `json:"recipient"`
	Lamports       uint64 `json:"lamports"`
	Signature      string `json:"signature"`
	Slot           int64  `json:"slot"`
	FeeLamports    int64  `json:"feeLamports"`
	RecipientDelta int64  `json:"recipientDeltaLamports"`
	SenderDelta    int64  `json:"senderDeltaLamports"`
	Finality       string `json:"finality"`
	ExplorerURL    string `json:"explorerUrl"`
}

func (r *RehearsalResult) JSON() JObj {
	return O(
		F("chain", r.Chain), F("genesis", r.Genesis), F("sender", r.Sender),
		F("recipient", r.Recipient), F("lamports", float64(r.Lamports)),
		F("signature", r.Signature), F("slot", r.Slot), F("feeLamports", r.FeeLamports),
		F("recipientDeltaLamports", r.RecipientDelta), F("senderDeltaLamports", r.SenderDelta),
		F("finality", r.Finality), F("explorerUrl", r.ExplorerURL),
	)
}

// RunDevnetRehearsal transfers lamports from a local test key to a fresh
// recipient and returns a receipt only if the transaction is finalized and both
// balance deltas match. It never resends an unknown outcome: the caller gets the
// signature to look up instead.
func RunDevnetRehearsal(chain *Chain, sender ed25519.PrivateKey, lamports uint64, publish func(string, JObj)) (*RehearsalResult, error) {
	if publish == nil {
		publish = func(string, JObj) {}
	}
	if chain.Network() != networkDevnet {
		return nil, fmt.Errorf("el ensayo solo corre en devnet (EXECUTION_NETWORK=devnet)")
	}
	senderPub := sender.Public().(ed25519.PublicKey)
	genesis, err := chain.GenesisHash()
	if err != nil {
		return nil, err
	}
	if genesis != genesisDevnet {
		return nil, fmt.Errorf("genesis distinto de Solana devnet")
	}
	publish("genesis-checked", O(F("chain", "solana:devnet"), F("genesis", genesis)))

	recipientSeed := make([]byte, ed25519.SeedSize)
	copy(recipientSeed, genesis[:ed25519.SeedSize])
	recipientPub := ed25519.NewKeyFromSeed(recipientSeed).Public().(ed25519.PublicKey)
	if bytesEqual(recipientPub, senderPub) {
		return nil, fmt.Errorf("el destino debe ser otra cuenta")
	}

	balance, err := chain.Balance(base58Encode(senderPub))
	if err != nil {
		return nil, err
	}
	publish("balance-checked", O(F("address", base58Encode(senderPub)), F("lamports", balance), F("commitment", "finalized")))
	if balance < int64(lamports)+RehearsalMinBalance-RehearsalLamports {
		return nil, fmt.Errorf("saldo insuficiente: fondeá %s una vez con el faucet web de devnet y reintentá", base58Encode(senderPub))
	}

	blockhash, err := chain.LatestBlockhash()
	if err != nil {
		return nil, err
	}
	message, err := buildSolTransferMessage(senderPub, recipientPub, lamports, blockhash)
	if err != nil {
		return nil, err
	}
	signature := ed25519.Sign(sender, message)
	signatureB58 := base58Encode(signature)
	signedB64 := base64.StdEncoding.EncodeToString(AssembleSignedTx(signature, message))
	publish("submission-intent", O(
		F("sender", base58Encode(senderPub)), F("recipient", base58Encode(recipientPub)),
		F("lamports", float64(lamports)), F("signature", signatureB58),
		F("signing", "automated-test-key")))

	sent, err := chain.SendRaw(signedB64)
	if err != nil {
		return nil, err
	}
	if sent != signatureB58 {
		return nil, fmt.Errorf("el RPC devolvió otra firma (%s): no reenviar", sent)
	}
	publish("submission-acknowledged", O(F("signature", sent)))
	tx, err := chain.WaitFinalized(sent, 90*time.Second)
	if err != nil {
		publish("submission-unverified", O(F("signature", sent), F("reason", errMsg(err))))
		return nil, err
	}
	if tx == nil {
		return nil, fmt.Errorf("sin finalidad todavía: consultá %s, no reenviar", chain.ExplorerURL(sent))
	}
	if tx.Err != nil {
		return nil, fmt.Errorf("la transacción quedó con error: %s", string(MarshalJS(tx.Err)))
	}
	recipientDelta, ok := tx.LamportDelta(1)
	if !ok {
		return nil, fmt.Errorf("la transacción no trae balances para el destino")
	}
	senderDelta, _ := tx.LamportDelta(0)
	if recipientDelta != int64(lamports) {
		return nil, fmt.Errorf("delta del destino %d, se esperaban %d", recipientDelta, lamports)
	}
	if senderDelta != -int64(lamports)-tx.FeeLamports {
		return nil, fmt.Errorf("delta del emisor %d no coincide con monto+fee %d", senderDelta, tx.FeeLamports)
	}
	result := &RehearsalResult{
		Chain: "solana:devnet", Genesis: genesis,
		Sender: base58Encode(senderPub), Recipient: base58Encode(recipientPub), Lamports: lamports,
		Signature: sent, Slot: tx.Slot, FeeLamports: tx.FeeLamports,
		RecipientDelta: recipientDelta, SenderDelta: senderDelta,
		Finality: "finalized", ExplorerURL: chain.ExplorerURL(sent),
	}
	publish("transfer-finalized", result.JSON())
	return result, nil
}
