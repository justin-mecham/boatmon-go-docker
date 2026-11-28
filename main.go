package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	cfg := LoadConfig()

	store, err := OpenStore(cfg.DBPath, cfg.StaleSeconds)
	if err != nil {
		log.Fatalf("boatmon: database init failed (%s): %v", cfg.DBPath, err)
	}
	defer store.Close()

	srv := NewServer(cfg, store)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv.StartWatchdog(ctx, 10*time.Second)

	httpServer := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           srv,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       120 * time.Second,
		// WriteTimeout is intentionally 0 so long-lived /api/stream SSE connections remain open.
	}

	go func() {
		log.Printf("boatmon v%s listening on :%s (db=%s, api_token=%v, ingest_token=%v)",
			cfg.Version, cfg.Port, cfg.DBPath, cfg.APIToken != "", cfg.IngestToken != "")
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("boatmon: listen failed: %v", err)
		}
	}()

	<-ctx.Done()
	log.Printf("boatmon: shutting down gracefully...")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		log.Printf("boatmon: graceful shutdown error: %v", err)
	}
}
