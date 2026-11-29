package onda

import (
	"sync"
	"time"
)

// events.go ports events.ts: the SSE hub. Per-user events are routed by
// userId only; a client never receives another user's events.

type QuoteTick struct {
	Symbol            string
	Mint              string
	PriceUsd          any
	PriceChange24hPct any
	AsOf              string
}

type sseClient struct {
	userID string
	send   func(event string, data any) bool
}

type EventHub struct {
	mu      sync.Mutex
	clients map[*sseClient]struct{}
	app     *App
	tickMu  sync.Mutex
	started bool
	stopCh  chan struct{}
}

func NewEventHub() *EventHub {
	return &EventHub{clients: map[*sseClient]struct{}{}}
}

func (h *EventHub) Add(userID string, send func(event string, data any) bool) func() {
	c := &sseClient{userID: userID, send: send}
	h.mu.Lock()
	h.clients[c] = struct{}{}
	h.mu.Unlock()
	return func() {
		h.mu.Lock()
		delete(h.clients, c)
		h.mu.Unlock()
	}
}

func (h *EventHub) Size() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.clients)
}

func (h *EventHub) EmitToUser(userID, event string, data any) {
	h.mu.Lock()
	var targets []*sseClient
	for c := range h.clients {
		if c.userID == userID {
			targets = append(targets, c)
		}
	}
	h.mu.Unlock()
	for _, c := range targets {
		if !c.send(event, data) {
			h.mu.Lock()
			delete(h.clients, c)
			h.mu.Unlock()
		}
	}
}

func (h *EventHub) EmitAll(event string, data any) {
	h.mu.Lock()
	targets := make([]*sseClient, 0, len(h.clients))
	for c := range h.clients {
		targets = append(targets, c)
	}
	h.mu.Unlock()
	for _, c := range targets {
		if !c.send(event, data) {
			h.mu.Lock()
			delete(h.clients, c)
			h.mu.Unlock()
		}
	}
}

func (h *EventHub) Confirmation(userID string, c *Row) {
	if c == nil {
		return
	}
	payload := O(
		F("id", c.Str("id")), F("status", c.Str("status")), F("symbol", c.Str("symbol")),
		F("side", c.Str("side")), F("mode", c.Str("mode")),
	)
	h.EmitToUser(userID, "confirmation", payload)
	if c.Str("status") == "executed" || c.Str("status") == "failed" {
		h.EmitToUser(userID, "portfolio", O(
			F("reason", "confirmation"), F("confirmationId", c.Str("id")), F("status", c.Str("status")),
		))
	}
}

func (a *App) QuoteSnapshot(now int64) []any {
	if now == 0 {
		now = NowMs()
	}
	asOf := isoMs(now)
	items := make([]any, 0, len(Registry))
	for i := range Registry {
		t := &Registry[i]
		d := a.up.JupiterPriceDetail(t.Mint)
		items = append(items, O(
			F("symbol", t.Symbol), F("mint", t.Mint),
			F("priceUsd", numPtr(d.USDPrice)), F("priceChange24hPct", numPtr(d.PriceChange24hPct)),
			F("asOf", asOf),
		))
	}
	return items
}

func (a *App) startPriceTicker(intervalMs int64) func() {
	h := a.hub
	h.tickMu.Lock()
	defer h.tickMu.Unlock()
	if h.started {
		return func() {}
	}
	h.started = true
	h.stopCh = make(chan struct{})
	stop := h.stopCh
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			// sleep in small slices so Stop works promptly
			slept := int64(0)
			for slept < intervalMs {
				select {
				case <-stop:
					return
				default:
				}
				sleepMs(50)
				slept += 50
			}
			if h.Size() == 0 {
				continue
			}
			h.EmitAll("quotes", O(F("items", a.QuoteSnapshot(0))))
		}
	}()
	return func() {
		h.tickMu.Lock()
		defer h.tickMu.Unlock()
		if h.started {
			close(h.stopCh)
			h.started = false
		}
	}
}

func sleepMs(ms int) { time.Sleep(time.Duration(ms) * time.Millisecond) }
