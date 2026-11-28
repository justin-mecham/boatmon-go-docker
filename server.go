package main

import (
	"context"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"time"
)

type Server struct {
	cfg       Config
	store     *Store
	hub       *SSEHub
	router    *http.ServeMux
	startedAt time.Time
	nowFn     func() time.Time
}

func NewServer(cfg Config, store *Store) *Server {
	s := &Server{
		cfg:       cfg,
		store:     store,
		hub:       NewSSEHub(),
		router:    http.NewServeMux(),
		startedAt: time.Now().UTC(),
		nowFn:     func() time.Time { return time.Now().UTC() },
	}
	s.routes()
	return s
}

func (s *Server) routes() {
	// Container & orchestrator health probes (never log bogus boat heartbeats).
	s.router.HandleFunc("GET /healthz", s.handleHealth)
	s.router.HandleFunc("GET /api/health", s.handleHealth)

	// Root & backward-compatible heartbeat endpoints.
	s.router.HandleFunc("GET /{$}", s.handleRoot)
	s.router.HandleFunc("POST /{$}", s.requireIngestAuth(s.handleLegacyHeartbeat))
	s.router.HandleFunc("GET /dashboard", s.requireUIAuth(s.serveIndexHTML))
	s.router.HandleFunc("GET /heartbeat", s.requireIngestAuth(s.handleLegacyHeartbeat))
	s.router.HandleFunc("POST /heartbeat", s.requireIngestAuth(s.handleLegacyHeartbeat))
	s.router.HandleFunc("GET /ping", s.requireIngestAuth(s.handleLegacyHeartbeat))
	s.router.HandleFunc("POST /ping", s.requireIngestAuth(s.handleLegacyHeartbeat))

	// Rich telemetry & log ingestion endpoints.
	s.router.HandleFunc("POST /api/heartbeat", s.requireIngestAuth(s.handleAPITelemetryIngest))
	s.router.HandleFunc("POST /api/telemetry", s.requireIngestAuth(s.handleAPITelemetryIngest))
	s.router.HandleFunc("POST /api/logs", s.requireIngestAuth(s.handlePostLog))

	// Dashboard & fleet management API.
	s.router.HandleFunc("GET /api/summary", s.requireUIAuth(s.handleSummary))
	s.router.HandleFunc("GET /api/vessels", s.requireUIAuth(s.handleListVessels))
	s.router.HandleFunc("GET /api/vessels/{id}", s.requireUIAuth(s.handleGetVessel))
	s.router.HandleFunc("DELETE /api/vessels/{id}", s.requireUIAuth(s.handleDeleteVessel))
	s.router.HandleFunc("GET /api/vessels/{id}/thresholds", s.requireUIAuth(s.handleGetThresholds))
	s.router.HandleFunc("PUT /api/vessels/{id}/thresholds", s.requireUIAuth(s.handlePutThresholds))
	s.router.HandleFunc("GET /api/telemetry", s.requireUIAuth(s.handleQueryTelemetry))
	s.router.HandleFunc("GET /api/telemetry/export.csv", s.requireUIAuth(s.handleExportTelemetryCSV))
	s.router.HandleFunc("GET /api/logs", s.requireUIAuth(s.handleQueryLogs))
	s.router.HandleFunc("GET /api/logs/export.csv", s.requireUIAuth(s.handleExportLogsCSV))
	s.router.HandleFunc("POST /api/import/legacy", s.requireUIAuth(s.handleImportLegacyLog))
	s.router.HandleFunc("GET /api/alerts", s.requireUIAuth(s.handleListAlerts))
	s.router.HandleFunc("POST /api/alerts/{id}/{action}", s.requireUIAuth(s.handleAlertAction))
	s.router.HandleFunc("POST /api/simulate", s.requireUIAuth(s.handleSimulate))
	s.router.HandleFunc("GET /api/stream", s.requireUIAuth(s.handleSSEStream))

	// Static frontend assets (CSS, JS, SVG icon).
	fs := http.FileServer(http.Dir(s.cfg.PublicDir))
	s.router.Handle("GET /style.css", fs)
	s.router.Handle("GET /app.js", fs)
	s.router.Handle("GET /favicon.svg", fs)
	s.router.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, filepath.Join(s.cfg.PublicDir, "favicon.svg"))
	})
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("X-Frame-Options", "SAMEORIGIN")

	start := time.Now()
	s.router.ServeHTTP(w, r)

	// Keep stdout logs concise; skip high-frequency health checks.
	if r.URL.Path != "/healthz" && !strings.HasPrefix(r.URL.Path, "/api/stream") {
		log.Printf("%s %s (%s)", r.Method, r.URL.Path, time.Since(start).Round(100*time.Microsecond))
	}
}

// StartWatchdog periodically evaluates staleness alerts and runs database retention cleanup.
func (s *Server) StartWatchdog(ctx context.Context, checkInterval time.Duration) {
	if checkInterval <= 0 {
		checkInterval = 10 * time.Second
	}
	_ = s.store.PruneOldRecords(ctx, s.cfg.RetentionDays, s.cfg.MaxLogRows, s.nowFn())

	checkTicker := time.NewTicker(checkInterval)
	pruneTicker := time.NewTicker(6 * time.Hour)

	go func() {
		defer checkTicker.Stop()
		defer pruneTicker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-checkTicker.C:
				s.runWatchdogSweep(ctx)
			case <-pruneTicker.C:
				if err := s.store.PruneOldRecords(ctx, s.cfg.RetentionDays, s.cfg.MaxLogRows, s.nowFn()); err != nil {
					log.Printf("retention prune error: %v", err)
				}
			}
		}
	}()
}

func (s *Server) runWatchdogSweep(ctx context.Context) {
	now := s.nowFn()
	vessels, err := s.store.ListVessels(ctx, now)
	if err != nil {
		return
	}
	anyAlertChanged := false
	for _, v := range vessels {
		changed, err := s.store.EvaluateVesselAlerts(ctx, v, now)
		if err != nil {
			continue
		}
		for _, a := range changed {
			anyAlertChanged = true
			s.hub.Broadcast("alert", a)
			dispatchAlertWebhook(s.cfg.AlertWebhookURL, a)
		}
	}
	if anyAlertChanged {
		if sum, err := s.buildSummary(ctx); err == nil {
			s.hub.Broadcast("snapshot", sum)
		}
	}
}
