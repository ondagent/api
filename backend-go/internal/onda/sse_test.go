package onda

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// sse.test.ts port: one authenticated stream per web session, per-user routing
// only, heartbeat that re-checks the session and closes revoked streams.

type sseEvent struct {
	event string
	data  string
	raw   string
}

func openSSE(t *testing.T, srv *httptest.Server, session string) (context.CancelFunc, <-chan sseEvent) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, "GET", srv.URL+"/api/v1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(&http.Cookie{Name: SESSION_COOKIE, Value: session})
	res, err := srv.Client().Do(req)
	if err != nil {
		cancel()
		t.Fatalf("sse connect: %v", err)
	}
	if res.StatusCode != 200 {
		cancel()
		t.Fatalf("sse status %d", res.StatusCode)
	}
	if ct := res.Header.Get("content-type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("sse content-type %q", ct)
	}
	events := make(chan sseEvent, 64)
	go func() {
		defer res.Body.Close()
		scanner := bufio.NewScanner(res.Body)
		scanner.Buffer(make([]byte, 0, 1<<20), 1<<20)
		var cur sseEvent
		for scanner.Scan() {
			line := scanner.Text()
			switch {
			case strings.HasPrefix(line, "event: "):
				cur.event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				cur.data = strings.TrimPrefix(line, "data: ")
			case strings.HasPrefix(line, ": "):
				cur.event = "comment"
				cur.raw = line
				events <- cur
				cur = sseEvent{}
			case line == "":
				if cur.event != "" {
					events <- cur
				}
				cur = sseEvent{}
			}
		}
		close(events)
	}()
	return cancel, events
}

func waitEvent(t *testing.T, events <-chan sseEvent, name string, timeout time.Duration) (sseEvent, bool) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				return sseEvent{}, false
			}
			if ev.event == name {
				return ev, true
			}
		case <-deadline:
			return sseEvent{}, false
		}
	}
}

func noEvent(t *testing.T, events <-chan sseEvent, name string, window time.Duration) {
	t.Helper()
	deadline := time.After(window)
	for {
		select {
		case ev := <-events:
			if ev.event == name {
				t.Fatalf("received unexpected %q event: %s", name, ev.data)
			}
		case <-deadline:
			return
		}
	}
}

func TestSSEUnauthorized(t *testing.T) {
	app, srv, err := ServeTest(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	status, body := doJSON(t, srv, "GET", "/api/v1/events", "", nil)
	if status != 401 {
		t.Fatalf("status %d body %s", status, body)
	}
	if errCode(body) != "UNAUTHORIZED" {
		t.Fatalf("code %q", errCode(body))
	}
}

func TestSSEIsolationAndLifecycle(t *testing.T) {
	app, srv, err := ServeTest(t, func(cfg *Config) {
		cfg.SSEHeartbeatMs = 300
		cfg.SSEPriceTickMs = 60_000 // price ticks are covered by the long probe
	})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	alice := mkUser(t, srv, "sse-alice@test.dev")
	bob := mkUser(t, srv, "sse-bob@test.dev")

	cancelA, eventsA := openSSE(t, srv, alice.session)
	defer cancelA()
	cancelB, eventsB := openSSE(t, srv, bob.session)
	defer cancelB()

	ready, ok := waitEvent(t, eventsA, "ready", 3*time.Second)
	if !ok || !strings.Contains(ready.data, `"version":"0.10.1"`) {
		t.Fatalf("ready event missing: %+v", ready)
	}
	if _, ok := waitEvent(t, eventsA, "quotes", 3*time.Second); !ok {
		t.Fatal("initial quotes snapshot missing")
	}

	// Alice's confirmation event reaches Alice only.
	chat := mustParse(t, mustDo(t, srv, "POST", "/api/v1/chat/message", `{"message":"Invertí 10 USD en el S&P 500"}`, alice.headers()))
	conf, _ := ObjGet(chat, "confirmation").(JObj)
	confID := strField(conf, "id")
	got, ok := waitEvent(t, eventsA, "confirmation", 3*time.Second)
	if !ok {
		t.Fatal("alice did not receive her confirmation event")
	}
	if !strings.Contains(got.data, confID) || !strings.Contains(got.data, `"status":"proposed"`) {
		t.Fatalf("unexpected confirmation payload %s", got.data)
	}
	noEvent(t, eventsB, "confirmation", 400*time.Millisecond)

	// Heartbeats keep the stream alive (comment lines) and re-check the session.
	if _, ok := waitEvent(t, eventsA, "comment", 3*time.Second); !ok {
		t.Fatal("no heartbeat comment received")
	}

	// Logout closes the open stream (the heartbeat finds the session gone).
	mustDo(t, srv, "POST", "/api/v1/auth/logout", "", alice.headers())
	closed := false
	deadline := time.After(3 * time.Second)
	for !closed {
		select {
		case _, ok := <-eventsA:
			if !ok {
				closed = true
			}
		case <-deadline:
			t.Fatal("stream stayed open after logout")
		}
	}
}

// TestSSELongLived proves a single stream survives past 90s with heartbeats.
// Skipped by `go test -short` (CI runs -short); run locally with:
//
//	go test ./internal/onda -run TestSSELongLived -timeout 180s -v
func TestSSELongLived(t *testing.T) {
	if testing.Short() {
		t.Skip("long-lived SSE probe (93s) skipped in -short mode")
	}
	app, srv, err := ServeTest(t, func(cfg *Config) {
		cfg.SSEHeartbeatMs = 5_000
		cfg.SSEPriceTickMs = 2_000
	})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	user := mkUser(t, srv, "sse-long@test.dev")
	cancel, events := openSSE(t, srv, user.session)
	defer cancel()

	start := time.Now()
	heartbeats, ticks := 0, 0
	deadline := time.After(93 * time.Second)
loop:
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatalf("stream closed after %v (expected > 90s)", time.Since(start))
			}
			switch ev.event {
			case "comment":
				heartbeats++
			case "quotes":
				ticks++
			}
			if time.Since(start) > 91*time.Second && heartbeats >= 15 && ticks >= 40 {
				break loop
			}
		case <-deadline:
			break loop
		}
	}
	elapsed := time.Since(start)
	if elapsed < 90*time.Second {
		t.Fatalf("stream only lived %v", elapsed)
	}
	if heartbeats < 15 {
		t.Fatalf("only %d heartbeats in %v", heartbeats, elapsed)
	}
	if ticks < 40 {
		t.Fatalf("only %d price ticks in %v", ticks, elapsed)
	}
	t.Logf("SSE stream lived %v with %d heartbeats and %d price ticks", elapsed.Round(time.Second), heartbeats, ticks)
}

func mustDo(t *testing.T, srv *httptest.Server, method, path, body string, headers map[string]string) string {
	t.Helper()
	status, respBody := doJSON(t, srv, method, path, body, headers)
	if status >= 400 {
		t.Fatalf("%s %s: %d %s", method, path, status, respBody)
	}
	return respBody
}

var _ = fmt.Sprint
