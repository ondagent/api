package onda

import (
	"fmt"
	"net/http/httptest"
	"testing"
)

func TestQuoteWithInvalidAmountDoesNotReachUpstream(t *testing.T) {
	tr := &offlineTransport{}
	cfg := DefaultConfig()
	app, err := New(cfg, testDBTarget(t), &Upstream{HTTP: tr})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	srv := httptest.NewServer(app.Handler())
	t.Cleanup(srv.Close)
	user := mkUser(t, srv, "ber54@test.dev")

	for _, amount := range []string{"", `,"amountUsd":0`, `,"amountUsd":-1`, `,"amountUsd":"Infinity"`} {
		st, body := doJSON(t, srv, "POST", "/api/v1/quotes",
			fmt.Sprintf("{\"symbol\":%q,\"side\":\"buy\"%s}", Registry[0].Symbol, amount), user.headers())
		if st != 422 || errCode(body) != "VALIDATION" {
			t.Fatalf("quote con monto inválido %q: %d %s", amount, st, body)
		}
	}
	if n := tr.calls; n != 0 {
		t.Fatalf("la quote sin monto hizo %d llamadas al upstream", n)
	}
	if n := len(app.db.AllRows("SELECT id FROM quotes")); n != 0 {
		t.Fatalf("la quote sin monto dejó %d filas", n)
	}
}

func TestQuoteUsesTheAmountTheClientSends(t *testing.T) {
	app, srv, err := ServeTest(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	t.Cleanup(srv.Close)
	user := mkUser(t, srv, "ber54-amount@test.dev")

	st, body := doJSON(t, srv, "POST", "/api/v1/quotes",
		fmt.Sprintf("{\"symbol\":%q,\"side\":\"buy\",\"amountUsd\":10}", Registry[0].Symbol), user.headers())
	if st != 200 {
		t.Fatalf("quote con amountUsd: %d %s", st, body)
	}
	quote := mustParse(t, body)
	if got := strField(quote, "inAmount"); got != "10000000" {
		t.Fatalf("inAmount %q, want 10000000 (10 USD en atómicos)", got)
	}
	row := app.db.GetRow("SELECT amount_in_atomic FROM quotes WHERE id=?", strField(quote, "quoteId"))
	if row == nil || row.Str("amount_in_atomic") != "10000000" {
		t.Fatalf("fila de la quote: %v", row)
	}
}
