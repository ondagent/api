package onda

import (
	"bytes"
	"encoding/base64"
	"testing"
)

// txpolicy_test.go drives the swap policy with synthetic transactions: the
// policy must refuse every shape that could move funds the quote did not
// describe, and must never pass a transaction it could not simulate.

type policyIx struct {
	program  int
	accounts []int
	data     []byte
}

func policyTxB64(t *testing.T, keys []string, ixs []policyIx) string {
	t.Helper()
	msg := []byte{1, 0, 1}
	msg = appendShortVec(msg, len(keys))
	for _, key := range keys {
		raw, err := DecodeBase58(key)
		if err != nil {
			t.Fatalf("clave %q inválida: %v", key, err)
		}
		msg = append(msg, raw...)
	}
	msg = append(msg, make([]byte, 32)...)
	msg = appendShortVec(msg, len(ixs))
	for _, ix := range ixs {
		msg = append(msg, byte(ix.program))
		msg = appendShortVec(msg, len(ix.accounts))
		for _, a := range ix.accounts {
			msg = append(msg, byte(a))
		}
		msg = appendShortVec(msg, len(ix.data))
		msg = append(msg, ix.data...)
	}
	return base64.StdEncoding.EncodeToString(AssembleSignedTx(make([]byte, 64), msg))
}

func transferCheckedIx(amount byte) []byte {
	return []byte{tokenTransferChk, amount, 0, 0, 0, 0, 0, 0, 0, 6}
}

type policyCase struct {
	name      string
	build     func(t *testing.T, keys []string) string
	simErr    any
	owners    map[string]string
	pre       map[string]string
	post      map[string]string
	violation string
}

func TestSwapPolicy(t *testing.T) {
	pub, _ := testKeypair(t)
	wallet := base58Encode(pub)
	usdcAta := base58Encode(bytes.Repeat([]byte{9}, 32))
	tokenAta := base58Encode(bytes.Repeat([]byte{8}, 32))
	routerVault := base58Encode(bytes.Repeat([]byte{5}, 32))
	attackerAta := base58Encode(bytes.Repeat([]byte{7}, 32))
	mint := base58Encode(bytes.Repeat([]byte{3}, 32))
	rogue := base58Encode(bytes.Repeat([]byte{4}, 32))

	base := []string{wallet, usdcAta, tokenAta, mint, tokenProgramID, jupiterV6Program}
	owners := map[string]string{usdcAta: wallet, tokenAta: wallet, routerVault: jupiterV6Program, attackerAta: rogue}
	preAmounts := map[string]string{usdcAta: "1000000", tokenAta: "0"}
	postAmounts := map[string]string{usdcAta: "500000", tokenAta: "1352249"}

	clean := func(t *testing.T, keys []string) string {
		return policyTxB64(t, keys, []policyIx{
			{program: 4, accounts: []int{1, 3, 2, 0}, data: transferCheckedIx(1)},
			{program: 5, accounts: []int{0, 1, 2}},
		})
	}
	cases := []policyCase{
		{name: "compra limpia usdc a token", build: clean},
		{
			name: "approve con delegate",
			build: func(t *testing.T, keys []string) string {
				return policyTxB64(t, keys, []policyIx{
					{program: 4, accounts: []int{1, 0, 2}, data: []byte{tokenApprove, 1, 0, 0, 0, 0, 0, 0, 0}},
					{program: 4, accounts: []int{1, 3, 2, 0}, data: transferCheckedIx(1)},
				})
			},
			violation: "approve_not_allowed",
		},
		{
			name: "approveChecked por sub-entrega",
			build: func(t *testing.T, keys []string) string {
				return policyTxB64(t, keys, []policyIx{
					{program: 4, accounts: []int{1, 3, 2, 0}, data: []byte{tokenApproveChk}},
				})
			},
			violation: "approve_not_allowed",
		},
		{
			name: "cierre de ATA ajena",
			build: func(t *testing.T, keys []string) string {
				return policyTxB64(t, keys, []policyIx{
					{program: 4, accounts: []int{2, 0, 0}, data: []byte{9}},
				})
			},
			violation: "instruction_not_allowed:9",
		},
		{
			name: "programa desconocido",
			build: func(t *testing.T, keys []string) string {
				withRogue := append(append([]string{}, keys...), rogue)
				return policyTxB64(t, withRogue, []policyIx{
					{program: 4, accounts: []int{1, 3, 2, 0}, data: transferCheckedIx(1)},
					{program: 6, accounts: []int{0, 1}},
				})
			},
			violation: "program_not_allowed",
		},
		{
			name: "transferencia extra a cuenta ajena",
			build: func(t *testing.T, keys []string) string {
				withForeign := append(append([]string{}, keys...), attackerAta)
				return policyTxB64(t, withForeign, []policyIx{
					{program: 4, accounts: []int{1, 3, 2, 0}, data: transferCheckedIx(1)},
					{program: 4, accounts: []int{1, 3, 6, 0}, data: transferCheckedIx(1)},
				})
			},
			violation: "transfer_to_foreign_account",
		},
		{
			name: "pagador de fees equivocado",
			build: func(t *testing.T, keys []string) string {
				swapped := append([]string{rogue}, keys...)
				return policyTxB64(t, swapped, []policyIx{
					{program: 5, accounts: []int{0, 1, 2}},
				})
			},
			violation: "fee_payer_not_the_bound_wallet",
		},
		{
			name:      "el destino no alcanza el minOut simulado",
			build:     clean,
			post:      map[string]string{usdcAta: "500000", tokenAta: "1000000"},
			violation: "min_out_not_met",
		},
		{
			name:      "la cuenta de origen no baja",
			build:     clean,
			post:      map[string]string{usdcAta: "1000000", tokenAta: "1352249"},
			violation: "input_did_not_decrease",
		},
		{
			name:      "simulación fallida",
			build:     clean,
			simErr:    "InstructionError: custom",
			violation: "simulation_failed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app, _, _, err := serveTestWithUpstream(t, nil, func(fx *FixtureUpstream) {
				fx.SimErr = tc.simErr
				fx.AccountOwnerFn = func(key string) (string, bool) {
					owner, ok := owners[key]
					return owner, ok
				}
				preAmts, postAmts := preAmounts, postAmounts
				if tc.pre != nil {
					preAmts = tc.pre
				}
				if tc.post != nil {
					postAmts = tc.post
				}
				fx.AmountFn = func(key string) (string, bool) { return preAmts[key], true }
				fx.PostAmountsFn = func(key string) (string, bool) { return postAmts[key], true }
			})
			if err != nil {
				t.Fatal(err)
			}
			defer app.Close()
			verdict, err := app.evaluatePolicy(tc.build(t, base), wallet, "1345487")
			if err != nil {
				t.Fatalf("policy error: %v", err)
			}
			if tc.violation == "" {
				if verdict.Verdict != policyVerdictOK {
					t.Fatalf("verdict %q, want ok (reasons %v)", verdict.Verdict, verdict.Reasons)
				}
				return
			}
			if verdict.Verdict != policyVerdictViolation {
				t.Fatalf("verdict %q, want violation", verdict.Verdict)
			}
			found := false
			for _, r := range verdict.Reasons {
				if len(r) >= len(tc.violation) && r[:len(tc.violation)] == tc.violation {
					found = true
				}
			}
			if !found {
				t.Fatalf("reasons %v do not include %q", verdict.Reasons, tc.violation)
			}
		})
	}
}

// TestSwapPolicyUnreadableTransaction: a transaction the policy cannot parse is
// a hard failure, never a pass.
func TestSwapPolicyUnreadableTransaction(t *testing.T) {
	app, _, _, err := serveTestWithUpstream(t, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	pub, _ := testKeypair(t)
	if _, err := app.evaluatePolicy("dHg=", base58Encode(pub), ""); err == nil {
		t.Fatal("una transacción ilegible tiene que fallar la política")
	}
}

// TestSwapPolicyV0LookupTables: a versioned message keeps its accounts outside
// the message, so the policy resolves them through the cluster before judging.
func TestSwapPolicyV0LookupTables(t *testing.T) {
	pub, _ := testKeypair(t)
	wallet := base58Encode(pub)
	usdcAta := base58Encode(bytes.Repeat([]byte{9}, 32))
	tokenAta := base58Encode(bytes.Repeat([]byte{8}, 32))
	mint := base58Encode(bytes.Repeat([]byte{3}, 32))
	lookupKey := base58Encode(bytes.Repeat([]byte{6}, 32))

	app, _, _, err := serveTestWithUpstream(t, nil, func(fx *FixtureUpstream) {
		fx.LookupFn = func(key string) ([]string, bool) {
			if key != lookupKey {
				return nil, false
			}
			return []string{mint, tokenProgramID, jupiterV6Program}, true
		}
		fx.AmountFn = func(key string) (string, bool) {
			switch key {
			case usdcAta:
				return "1000000", true
			case tokenAta:
				return "0", true
			}
			return "", false
		}
		fx.PostAmountsFn = func(key string) (string, bool) {
			switch key {
			case usdcAta:
				return "500000", true
			case tokenAta:
				return "1352249", true
			}
			return "", false
		}
		fx.AccountOwnerFn = func(key string) (string, bool) {
			switch key {
			case usdcAta, tokenAta:
				return wallet, true
			}
			return "", false
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	static := []string{wallet, usdcAta, tokenAta, lookupKey}
	msg := []byte{0x80, 1, 0, 1}
	msg = appendShortVec(msg, len(static))
	for _, key := range static {
		raw, err := DecodeBase58(key)
		if err != nil {
			t.Fatal(err)
		}
		msg = append(msg, raw...)
	}
	msg = append(msg, make([]byte, 32)...)
	msg = appendShortVec(msg, 1)
	msg = append(msg, 5)          // program: token Program, resolved via the lookup table
	msg = appendShortVec(msg, 4)  // accounts
	msg = append(msg, 1, 4, 2, 0) // source, mint, destination, owner
	data := transferCheckedIx(1)
	msg = appendShortVec(msg, len(data))
	msg = append(msg, data...)
	msg = appendShortVec(msg, 1)
	raw, err := DecodeBase58(lookupKey)
	if err != nil {
		t.Fatal(err)
	}
	msg = append(msg, raw...)
	msg = appendShortVec(msg, 0)
	msg = appendShortVec(msg, 0)

	txB64 := base64.StdEncoding.EncodeToString(AssembleSignedTx(make([]byte, 64), msg))
	verdict, err := app.evaluatePolicy(txB64, wallet, "1345487")
	if err != nil {
		t.Fatalf("policy error: %v", err)
	}
	if verdict.Verdict != policyVerdictOK {
		t.Fatalf("verdict %q, want ok (reasons %v)", verdict.Verdict, verdict.Reasons)
	}
	if len(verdict.Programs) == 0 || verdict.Programs[0] != tokenProgramID {
		t.Fatalf("programs %v, want the program resolved through the lookup table", verdict.Programs)
	}
}
