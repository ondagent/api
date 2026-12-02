package onda

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// The three runbook alerts: stuck executions, deliveries that failed after a
// signature existed, and policy refusals. The thresholds are the contract, so
// the tests walk them from below and at the line.

const opsTestToken = "ops-test-token-0123456789"

func opsApp(t *testing.T, token string) (*App, *httptest.Server) {
	t.Helper()
	app, srv, err := ServeTest(t, func(cfg *Config) {
		cfg.OpsToken = token
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	t.Cleanup(srv.Close)
	return app, srv
}

// insertConfirmation writes the minimum a confirmation needs, with the status
// and error code the alert reads.
func insertConfirmation(t *testing.T, app *App, id, status, code, leaseAt, executedAt string) {
	t.Helper()
	var lease, code2, executed any
	if leaseAt != "" {
		lease = leaseAt
	}
	if code != "" {
		code2 = code
	}
	if executedAt != "" {
		executed = executedAt
	}
	if _, err := app.db.Exec(`INSERT INTO confirmations(id,user_id,wallet_id,quote_id,mode,status,raw_intent,input_mint,output_mint,symbol,side,amount_in_atomic,quoted_out_atomic,min_out_atomic,slippage_bps,price_impact_pct,error_code,lease_expires_at,created_at,executed_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		id, "u-ops", "w-ops", "q-"+id, "paper", status, "{}", USDC.Mint, USDC.Mint, "SPYx", "buy", "1000000", "1000000", "1000000", 0, 0, code2, lease, NowIso(), executed); err != nil {
		t.Fatalf("insert confirmation %s: %v", id, err)
	}
}

func opsGet(t *testing.T, srv *httptest.Server, path, token string) (int, string) {
	t.Helper()
	headers := map[string]string{}
	if token != "" {
		headers["x-onda-ops-token"] = token
	}
	return doJSON(t, srv, "GET", path, "", headers)
}

func TestOpsRoutesNeedTheConfiguredToken(t *testing.T) {
	_, srvNoToken := opsApp(t, "")
	if st, _ := opsGet(t, srvNoToken, "/api/v1/ops/alerts", "cualquiera"); st != 404 {
		t.Fatalf("sin ONDA_OPS_TOKEN la ruta no tiene que existir: %d", st)
	}
	app, srv := opsApp(t, opsTestToken)
	if st, body := opsGet(t, srv, "/api/v1/ops/alerts", ""); st != 401 || !strings.Contains(body, "OPS_UNAUTHORIZED") {
		t.Fatalf("sin token: %d %s", st, body)
	}
	if st, body := opsGet(t, srv, "/api/v1/ops/alerts", "otro"); st != 401 {
		t.Fatalf("token equivocado: %d %s", st, body)
	}
	if st, body := opsGet(t, srv, "/api/v1/ops/alerts", opsTestToken); st != 200 {
		t.Fatalf("token correcto: %d %s", st, body)
	}
	snap := app.evaluateOpsAlerts()
	if snap.Status != "ok" || len(snap.Alerts) != 3 {
		t.Fatalf("base limpia: status=%q alerts=%d", snap.Status, len(snap.Alerts))
	}
}

func TestOpsStuckExecutionsAlert(t *testing.T) {
	app, _ := opsApp(t, opsTestToken)
	// A lease that expired 5 minutes ago, past the one-minute grace.
	insertConfirmation(t, app, "c-stuck", "executing", "", isoMs(NowMs()-5*60000), "")
	if got := countOf(app.evaluateOpsAlerts(), opsAlertStuck); got != 1 {
		t.Fatalf("stuck=%d, want 1", got)
	}
	// A lease that expired 10 seconds ago is still in flight, not stuck.
	insertConfirmation(t, app, "c-fresh", "executing", "", isoMs(NowMs()-10000), "")
	if got := countOf(app.evaluateOpsAlerts(), opsAlertStuck); got != 1 {
		t.Fatalf("stuck=%d tras una lease reciente, want 1", got)
	}
}

func TestOpsDeliveryAndPolicyAlerts(t *testing.T) {
	app, _ := opsApp(t, opsTestToken)
	now := NowIso()
	insertConfirmation(t, app, "d1", "failed", "MIN_OUT_NOT_MET", "", now)
	insertConfirmation(t, app, "d2", "failed", "CHAIN_TX_FAILED", "", now)
	if got := countOf(app.evaluateOpsAlerts(), opsAlertDelivery); got != 2 {
		t.Fatalf("delivery=%d con dos fallas, want 2 (umbral 3)", got)
	}
	alertState(t, app, opsAlertDelivery, "ok")
	insertConfirmation(t, app, "d3", "failed", "SIGNED_TRANSACTION_MISMATCH", "", now)
	alertState(t, app, opsAlertDelivery, "firing")

	// One policy violation is already worth reporting.
	insertConfirmation(t, app, "p1", "failed", "TX_POLICY_VIOLATION", "", now)
	alertState(t, app, opsAlertPolicy, "firing")
	if got := countOf(app.evaluateOpsAlerts(), opsAlertPolicy); got != 1 {
		t.Fatalf("policy=%d, want 1", got)
	}

	// A failure outside the 15-minute window does not count.
	old := isoMs(NowMs() - 60*60000)
	insertConfirmation(t, app, "d-old", "failed", "CHAIN_TX_FAILED", "", old)
	if got := countOf(app.evaluateOpsAlerts(), opsAlertDelivery); got != 3 {
		t.Fatalf("delivery=%d con una falla vieja fuera de ventana, want 3", got)
	}
}

func TestOpsMetricsArePrometheusText(t *testing.T) {
	app, srv := opsApp(t, opsTestToken)
	insertConfirmation(t, app, "p1", "failed", "TX_POLICY_VIOLATION", "", NowIso())
	st, body := opsGet(t, srv, "/api/v1/ops/metrics", opsTestToken)
	if st != 200 {
		t.Fatalf("metrics %d %s", st, body)
	}
	for _, want := range []string{
		`onda_alert_firing{alert="policy_failures"`,
		`} 1`,
		`onda_alert_count{alert="policy_failures"} 1`,
		`onda_alert_firing{alert="stuck_executions"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics sin %q:\n%s", want, body)
		}
	}
}

// The structured log fires on the transition only: one line when the alert
// starts and one when it resolves, nothing in between.
func TestOpsAlertsLogOnTransitionOnly(t *testing.T) {
	app, _ := opsApp(t, opsTestToken)
	app.logOpsAlerts(app.evaluateOpsAlerts())
	if app.opsState[opsAlertStuck] != "ok" || app.opsState[opsAlertDelivery] != "ok" || app.opsState[opsAlertPolicy] != "ok" {
		t.Fatalf("estado inicial: %v", app.opsState)
	}
	insertConfirmation(t, app, "c-stuck", "executing", "", isoMs(NowMs()-5*60000), "")
	app.logOpsAlerts(app.evaluateOpsAlerts())
	if app.opsState[opsAlertStuck] != "firing" {
		t.Fatalf("tras la alerta: %v", app.opsState)
	}
	app.db.Run("UPDATE confirmations SET status='expired' WHERE id='c-stuck'")
	app.logOpsAlerts(app.evaluateOpsAlerts())
	if app.opsState[opsAlertStuck] != "ok" {
		t.Fatalf("tras resolver: %v", app.opsState)
	}
}

func TestOpsUnreadableSignalIsNotSilence(t *testing.T) {
	app, _ := opsApp(t, opsTestToken)
	if _, err := app.db.Exec("DROP TABLE confirmations"); err != nil {
		t.Fatal(err)
	}
	snap := app.evaluateOpsAlerts()
	if snap.Status != "unavailable" || len(snap.Alerts) != 1 || snap.Alerts[0].State != "firing" {
		t.Fatalf("una señal ilegible tiene que reportarse: %+v", snap)
	}
}

func countOf(snap *OpsSnapshot, name string) int {
	for _, alert := range snap.Alerts {
		if alert.Name == name {
			return alert.Count
		}
	}
	return -1
}

func alertState(t *testing.T, app *App, name, want string) {
	t.Helper()
	for _, alert := range app.evaluateOpsAlerts().Alerts {
		if alert.Name == name {
			if alert.State != want {
				t.Fatalf("%s en estado %q, want %q (count %d, threshold %d)", name, alert.State, want, alert.Count, alert.Threshold)
			}
			return
		}
	}
	t.Fatalf("no encuentro la alerta %s", name)
}
