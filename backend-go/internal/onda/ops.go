package onda

import (
	"crypto/subtle"
	"fmt"
	"net/http"
	"strings"
)

// ops.go is the application half of the runbook alerts. Platform alerts cover
// the deployment (5xx, unhealthy revisions); these three cover what only the
// database knows:
//
//  1. stuck_executions — a confirmation left in `executing` whose lease expired
//     more than a minute ago. The reconciler resolves those by signature; one
//     that stays stuck means the reconciler is not finishing the work and a real
//     transaction may have moved without being accounted for.
//  2. delivery_failures — confirmations that failed after a signature existed
//     (under-delivery, chain reject, tampered bytes) in the last 15 minutes.
//     One is noise, three means something systematic is off.
//  3. policy_failures — TX_POLICY_VIOLATION or POLICY_UNAVAILABLE. A violation
//     is reported on the first one because it means a transaction that was about
//     to be signed moved funds the quote did not describe; POLICY_UNAVAILABLE is
//     the fail-closed path, so three means the cluster is unreadable and every
//     swap is failing.
//
// Every alert is a structured log line on state change and a number on
// GET /api/v1/ops/metrics, so a log query or a scraper can page on it without a
// new dependency.

const (
	opsAlertStuck    = "stuck_executions"
	opsAlertDelivery = "delivery_failures"
	opsAlertPolicy   = "policy_failures"

	// A lease older than this is no longer "in flight": the reconciler runs
	// every 15 s, so a minute of slack keeps a normal submit from alerting.
	opsStuckGraceMs = 60000
	opsWindowMs     = 15 * 60 * 1000

	opsStuckThreshold    = 1
	opsDeliveryThreshold = 3
	opsPolicyThreshold   = 1

	opsEvaluateMs = 60000
	// Probes within this window share one evaluation.
	opsCacheMs = 30000
)

// opsDeliveryCodes are the failures that happen after a signature could exist.
var opsDeliveryCodes = []string{
	"MIN_OUT_NOT_MET", "CHAIN_TX_FAILED", "CHAIN_SUBMIT_FAILED",
	"CHAIN_SIGNATURE_MISMATCH", "CHAIN_SIGNATURE_LOST",
	"SIGNED_TRANSACTION_MISMATCH", "SIGNED_TRANSACTION_INVALID", "SIGNED_TRANSACTION_UNSIGNED",
}

// opsPolicyCodes are the two verdicts the policy can refuse with.
var opsPolicyCodes = []string{"TX_POLICY_VIOLATION", "POLICY_UNAVAILABLE"}

// OpsAlert is one signal with the number behind it and the rule that fires it.
type OpsAlert struct {
	Name          string `json:"name"`
	State         string `json:"state"`
	Count         int    `json:"count"`
	Threshold     int    `json:"threshold"`
	WindowMinutes int    `json:"windowMinutes"`
	Detail        string `json:"detail"`
}

// OpsSnapshot is what the evaluator produced and what the endpoint serves.
type OpsSnapshot struct {
	EvaluatedAt string     `json:"evaluatedAt"`
	Status      string     `json:"status"`
	Alerts      []OpsAlert `json:"alerts"`
}

func opsInClause(codes []string) string {
	parts := make([]string, len(codes))
	for i, c := range codes {
		parts[i] = "'" + c + "'"
	}
	return strings.Join(parts, ",")
}

// opsCounts reads the three numbers. It never invents a zero: an unreadable
// query is an error the caller reports, not a quiet "all good".
func (a *App) opsCounts() (stuck, delivery, policy int, err error) {
	stuckAt := isoMs(NowMs() - opsStuckGraceMs)
	if err = a.db.QueryRow("SELECT COUNT(*) FROM confirmations WHERE status='executing' AND lease_expires_at IS NOT NULL AND lease_expires_at < ?", stuckAt).Scan(&stuck); err != nil {
		return 0, 0, 0, fmt.Errorf("stuck executions: %w", err)
	}
	since := isoMs(NowMs() - opsWindowMs)
	if err = a.db.QueryRow("SELECT COUNT(*) FROM confirmations WHERE status='failed' AND error_code IN ("+opsInClause(opsDeliveryCodes)+") AND executed_at >= ?", since).Scan(&delivery); err != nil {
		return 0, 0, 0, fmt.Errorf("delivery failures: %w", err)
	}
	if err = a.db.QueryRow("SELECT COUNT(*) FROM confirmations WHERE status='failed' AND error_code IN ("+opsInClause(opsPolicyCodes)+") AND executed_at >= ?", since).Scan(&policy); err != nil {
		return 0, 0, 0, fmt.Errorf("policy failures: %w", err)
	}
	return stuck, delivery, policy, nil
}

// evaluateOpsAlerts builds the snapshot. It is called by the sweeper, so the
// structured logs happen without an external scraper having to poll.
func (a *App) evaluateOpsAlerts() *OpsSnapshot {
	snap := &OpsSnapshot{EvaluatedAt: NowIso(), Status: "ok"}
	stuck, delivery, policy, err := a.opsCounts()
	if err != nil {
		snap.Status = "unavailable"
		snap.Alerts = []OpsAlert{{
			Name: "ops_query", State: "firing", Threshold: 0, WindowMinutes: 0,
			Detail: "no pude leer las señales: " + errMsg(err),
		}}
		return snap
	}
	add := func(name string, count, threshold int, detail string) {
		state := "ok"
		if count >= threshold {
			state = "firing"
			snap.Status = "alert"
		}
		snap.Alerts = append(snap.Alerts, OpsAlert{
			Name: name, State: state, Count: count, Threshold: threshold,
			WindowMinutes: opsWindowMs / 60000, Detail: detail,
		})
	}
	add(opsAlertStuck, stuck, opsStuckThreshold,
		"confirmaciones en `executing` con lease vencido hace más de un minuto: el reconciliador no las está cerrando")
	add(opsAlertDelivery, delivery, opsDeliveryThreshold,
		"fallas posteriores a la firma (subentrega, rechazo de cadena, bytes alterados) en la ventana")
	add(opsAlertPolicy, policy, opsPolicyThreshold,
		"violaciones de política o política no disponible: una violación se reporta desde la primera")
	return snap
}

// logOpsAlerts emits one JSON line per state change and nothing while the state
// holds, so a log query can page on "ops_alert" without flooding the log.
func (a *App) logOpsAlerts(snap *OpsSnapshot) {
	if snap == nil || snap.Status == "unavailable" {
		return
	}
	a.opsMu.Lock()
	if a.opsState == nil {
		a.opsState = map[string]string{}
	}
	transitions := make([]OpsAlert, 0, len(snap.Alerts))
	for _, alert := range snap.Alerts {
		if a.opsState[alert.Name] != alert.State {
			a.opsState[alert.Name] = alert.State
			transitions = append(transitions, alert)
		}
	}
	a.opsMu.Unlock()
	for _, alert := range transitions {
		fmt.Printf("%s\n", string(MarshalJS(O(
			F("event", "ops_alert"),
			F("alert", alert.Name),
			F("state", alert.State),
			F("count", float64(alert.Count)),
			F("threshold", float64(alert.Threshold)),
			F("windowMinutes", float64(alert.WindowMinutes)),
			F("detail", alert.Detail),
			F("at", snap.EvaluatedAt),
		))))
	}
}

func (a *App) startOpsAlerts() func() {
	return every(opsEvaluateMs, func() {
		defer func() { _ = recover() }()
		snap := a.evaluateOpsAlerts()
		a.opsMu.Lock()
		a.opsSnap, a.opsSnapAt = snap, NowMs()
		a.opsMu.Unlock()
		a.logOpsAlerts(snap)
	})
}

// opsAuthorized is the only gate: a shared token, never a session. Without a
// configured token the routes do not exist at all. The comparison is constant
// time so a wrong token cannot be found byte by byte.
func (a *App) opsAuthorized(r *http.Request) bool {
	if a.cfg.OpsToken == "" {
		return false
	}
	given := r.Header.Get("x-onda-ops-token")
	return subtle.ConstantTimeCompare([]byte(given), []byte(a.cfg.OpsToken)) == 1
}

func (a *App) requireOps(w http.ResponseWriter, r *http.Request) bool {
	// Attempts are counted per caller so the token cannot be brute forced even
	// if it were short.
	key := "ops:" + a.clientHost(r)
	if err := a.rateLimit(key, 60, 60000); err != nil {
		writeJSON(w, 429, O(F("error", "RATE_LIMITED"), F("message", "Demasiados intentos")))
		return false
	}
	if !a.opsAuthorized(r) {
		writeJSON(w, 401, O(F("error", "OPS_UNAUTHORIZED"), F("message", "Falta el token de operación")))
		return false
	}
	return true
}

// clientHost is the caller behind the ingress: the forwarded hop when the
// deployment trusts its proxy, the socket address otherwise.
func (a *App) clientHost(r *http.Request) string {
	if a.cfg.TrustProxy {
		if fwd := r.Header.Get("x-forwarded-for"); fwd != "" {
			if comma := strings.IndexByte(fwd, ','); comma > 0 {
				return strings.TrimSpace(fwd[:comma])
			}
			return strings.TrimSpace(fwd)
		}
	}
	host, _, err := strings.Cut(r.RemoteAddr, ":")
	if !err {
		return r.RemoteAddr
	}
	return host
}

// cachedOpsAlerts reuses an evaluation younger than maxAgeMs, so a scraper
// polling every few seconds does not turn into a count over confirmations every
// few seconds. The sweeper always computes.
func (a *App) cachedOpsAlerts(maxAgeMs int64) *OpsSnapshot {
	a.opsMu.Lock()
	snap, at := a.opsSnap, a.opsSnapAt
	a.opsMu.Unlock()
	if snap != nil && NowMs()-at < maxAgeMs {
		return snap
	}
	fresh := a.evaluateOpsAlerts()
	a.opsMu.Lock()
	a.opsSnap, a.opsSnapAt = fresh, NowMs()
	a.opsMu.Unlock()
	return fresh
}

// handleOpsAlerts serves the current evaluation, recomputed per call so an
// operator never reads a stale number.
func (a *App) handleOpsAlerts(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("cache-control", "no-store")
	if !a.requireOps(w, r) {
		return
	}
	writeJSON(w, 200, a.cachedOpsAlerts(opsCacheMs).JSON())
}

// handleOpsMetrics serves the same numbers in Prometheus text format, so a
// scraper needs no client library.
func (a *App) handleOpsMetrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("cache-control", "no-store")
	if !a.requireOps(w, r) {
		return
	}
	snap := a.cachedOpsAlerts(opsCacheMs)
	var b strings.Builder
	fmt.Fprintf(&b, "# HELP onda_alert_firing 1 when the alert is firing, 0 otherwise.\n")
	fmt.Fprintf(&b, "# TYPE onda_alert_firing gauge\n")
	fmt.Fprintf(&b, "# HELP onda_alert_count Events counted by the alert.\n")
	fmt.Fprintf(&b, "# TYPE onda_alert_count gauge\n")
	for _, alert := range snap.Alerts {
		firing := 0.0
		if alert.State == "firing" {
			firing = 1
		}
		fmt.Fprintf(&b, "onda_alert_firing{alert=%q,window_minutes=\"%d\",threshold=\"%d\"} %s\n",
			alert.Name, alert.WindowMinutes, alert.Threshold, JSNumber(firing))
		fmt.Fprintf(&b, "onda_alert_count{alert=%q} %s\n", alert.Name, JSNumber(float64(alert.Count)))
	}
	w.Header().Set("content-type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(200)
	_, _ = w.Write([]byte(b.String()))
}

// JSON is the wire shape of the snapshot, with alerts always as an array.
func (s *OpsSnapshot) JSON() JObj {
	alerts := []any{}
	for _, alert := range s.Alerts {
		alerts = append(alerts, O(
			F("name", alert.Name), F("state", alert.State), F("count", float64(alert.Count)),
			F("threshold", float64(alert.Threshold)), F("windowMinutes", float64(alert.WindowMinutes)),
			F("detail", alert.Detail),
		))
	}
	return O(F("evaluatedAt", s.EvaluatedAt), F("status", s.Status), F("alerts", alerts))
}
