package main

import (
	"net/http"
	"time"

	"onda/backend-go/internal/onda"
)

func newServer(addr string, app *onda.App) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           app.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
}
