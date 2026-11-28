package main

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.store.Ping(ctx); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"ok":    false,
			"error": err.Error(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"service":        "boatmon",
		"version":        s.cfg.Version,
		"uptime_seconds": int64(time.Since(s.startedAt).Seconds()),
		"sse_clients":    s.hub.ClientCount(),
	})
}

// handleRoot preserves 2016 wire compatibility ("logging time") for headless HTTP pings
// while serving the modern marine telemetry dashboard to HTML browsers.
func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	hasPingParams := q.Has("heartbeat") || q.Has("ping") || q.Has("v") || q.Has("battery_v") || q.Has("house_battery_v") || q.Has("msg")
	wantsHTML := strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html")

	if s.cfg.LegacyRootPing && (!wantsHTML || hasPingParams) {
		s.requireIngestAuth(s.handleLegacyHeartbeat)(w, r)
		return
	}
	s.requireUIAuth(s.serveIndexHTML)(w, r)
}

func (s *Server) serveIndexHTML(w http.ResponseWriter, r *http.Request) {
	indexPath := filepath.Join(s.cfg.PublicDir, "index.html")
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeFile(w, r, indexPath)
}

func (s *Server) handleLegacyHeartbeat(w http.ResponseWriter, r *http.Request) {
	in, err := ParseTelemetryRequest(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if in.Source == "" {
		in.Source = "legacy-ping"
	}
	res, err := s.ingestAndBroadcast(r.Context(), in, clientIP(r))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	if strings.Contains(r.Header.Get("Accept"), "application/json") ||
		strings.Contains(r.Header.Get("Content-Type"), "application/json") {
		writeJSON(w, http.StatusOK, res)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, "logging time")
}

func (s *Server) handleAPITelemetryIngest(w http.ResponseWriter, r *http.Request) {
	in, err := ParseTelemetryRequest(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if in.Source == "" {
		in.Source = "api-telemetry"
	}
	res, err := s.ingestAndBroadcast(r.Context(), in, clientIP(r))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) ingestAndBroadcast(ctx context.Context, in TelemetryInput, remoteAddr string) (IngestResult, error) {
	now := s.nowFn()
	res, err := s.store.Ingest(ctx, s.cfg, in, remoteAddr, now)
	if err != nil {
		return IngestResult{}, err
	}
	s.hub.Broadcast("ingest", res)
	for _, a := range res.ChangedAlerts {
		s.hub.Broadcast("alert", a)
		dispatchAlertWebhook(s.cfg.AlertWebhookURL, a)
	}
	return res, nil
}

func (s *Server) buildSummary(ctx context.Context) (FleetSummary, error) {
	now := s.nowFn()
	vessels, err := s.store.ListVessels(ctx, now)
	if err != nil {
		return FleetSummary{}, err
	}
	alerts, err := s.store.ListAlerts(ctx, "", "active", 100)
	if err != nil {
		return FleetSummary{}, err
	}
	hb, logsCnt, telCnt, _ := s.store.Counts(ctx)

	online := 0
	for _, v := range vessels {
		if v.Online {
			online++
		}
	}
	crit := 0
	for _, a := range alerts {
		if a.Severity == "critical" {
			crit++
		}
	}

	return FleetSummary{
		Version:         s.cfg.Version,
		BuildDate:       s.cfg.BuildDate,
		UptimeSeconds:   int64(time.Since(s.startedAt).Seconds()),
		AuthEnabled:     s.cfg.APIToken != "",
		IngestProtected: s.cfg.IngestToken != "",
		TotalVessels:    len(vessels),
		OnlineVessels:   online,
		OpenAlerts:      len(alerts),
		CriticalAlerts:  crit,
		TotalHeartbeats: hb,
		TotalLogs:       logsCnt,
		TotalTelemetry:  telCnt,
		Vessels:         vessels,
		ActiveAlerts:    alerts,
	}, nil
}

func (s *Server) handleSummary(w http.ResponseWriter, r *http.Request) {
	sum, err := s.buildSummary(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, sum)
}

func (s *Server) handleListVessels(w http.ResponseWriter, r *http.Request) {
	vessels, err := s.store.ListVessels(r.Context(), s.nowFn())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"vessels": vessels})
}

func (s *Server) handleGetVessel(w http.ResponseWriter, r *http.Request) {
	id := sanitizeVesselID(r.PathValue("id"))
	v, ok, err := s.store.GetVessel(r.Context(), id, s.nowFn())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !ok {
		writeJSONError(w, http.StatusNotFound, "vessel not found")
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) handleDeleteVessel(w http.ResponseWriter, r *http.Request) {
	id := sanitizeVesselID(r.PathValue("id"))
	if err := s.store.DeleteVessel(r.Context(), id); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if sum, err := s.buildSummary(r.Context()); err == nil {
		s.hub.Broadcast("snapshot", sum)
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": id})
}

func (s *Server) handleGetThresholds(w http.ResponseWriter, r *http.Request) {
	id := sanitizeVesselID(r.PathValue("id"))
	rule, err := s.store.GetThresholds(r.Context(), id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, rule)
}

type updateThresholdsRequest struct {
	ThresholdRule
	SetAnchorToCurrent bool `json:"set_anchor_to_current"`
}

func (s *Server) handlePutThresholds(w http.ResponseWriter, r *http.Request) {
	id := sanitizeVesselID(r.PathValue("id"))
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var req updateThresholdsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid threshold payload")
		return
	}
	req.VesselID = id

	now := s.nowFn()
	if req.SetAnchorToCurrent {
		if v, ok, err := s.store.GetVessel(r.Context(), id, now); err == nil && ok && v.Lat != nil && v.Lon != nil {
			req.AnchorLat = v.Lat
			req.AnchorLon = v.Lon
			req.AnchorEnabled = true
		}
	}

	saved, err := s.store.UpsertThresholds(r.Context(), req.ThresholdRule)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Recompute anchor distance and re-evaluate alerts immediately.
	if v, ok, err := s.store.GetVessel(r.Context(), id, now); err == nil && ok {
		var anchorDist *float64
		if saved.AnchorEnabled && saved.AnchorLat != nil && saved.AnchorLon != nil && v.Lat != nil && v.Lon != nil {
			d := HaversineMeters(*saved.AnchorLat, *saved.AnchorLon, *v.Lat, *v.Lon)
			anchorDist = &d
		}
		_, _ = s.store.db.ExecContext(r.Context(), `UPDATE vessels SET anchor_distance_m = ? WHERE id = ?`, floatPtrToNull(anchorDist), id)
		v, _, _ = s.store.GetVessel(r.Context(), id, now)
		changed, _ := s.store.EvaluateVesselAlerts(r.Context(), v, now)
		for _, a := range changed {
			s.hub.Broadcast("alert", a)
		}
		if sum, err := s.buildSummary(r.Context()); err == nil {
			s.hub.Broadcast("snapshot", sum)
		}
	}

	writeJSON(w, http.StatusOK, saved)
}

func (s *Server) handleQueryTelemetry(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	vesselID := q.Get("vessel_id")
	limit := parseIntClamp(q.Get("limit"), 240, 1, 2000)
	since := q.Get("since")
	if since == "" {
		if hours := parseIntClamp(q.Get("hours"), 0, 0, 24*365); hours > 0 {
			since = s.nowFn().UTC().Add(-time.Duration(hours) * time.Hour).Format(time.RFC3339)
		}
	}

	points, err := s.store.QueryTelemetry(r.Context(), vesselID, since, limit)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"telemetry": points})
}

func (s *Server) handleExportTelemetryCSV(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	vesselID := q.Get("vessel_id")
	points, err := s.store.QueryTelemetry(r.Context(), vesselID, q.Get("since"), parseIntClamp(q.Get("limit"), 1000, 1, 2000))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="boatmon-telemetry.csv"`)
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{
		"id", "vessel_id", "recorded_at", "source", "house_battery_v", "starter_battery_v",
		"battery_current_a", "shore_power", "bilge_active", "bilge_cycles", "cabin_temp_c",
		"engine_temp_c", "water_temp_c", "humidity_pct", "barometer_hpa", "wind_speed_kts",
		"lat", "lon", "sog_kts", "anchor_distance_m",
	})
	for _, p := range points {
		_ = cw.Write([]string{
			strconv.FormatInt(p.ID, 10),
			p.VesselID,
			p.RecordedAt,
			p.Source,
			csvFloat(p.HouseBatteryV),
			csvFloat(p.StarterBatteryV),
			csvFloat(p.BatteryCurrentA),
			csvBool(p.ShorePower),
			csvBool(p.BilgeActive),
			csvInt(p.BilgeCycles),
			csvFloat(p.CabinTempC),
			csvFloat(p.EngineTempC),
			csvFloat(p.WaterTempC),
			csvFloat(p.HumidityPct),
			csvFloat(p.BarometerHPa),
			csvFloat(p.WindSpeedKts),
			csvFloat(p.Lat),
			csvFloat(p.Lon),
			csvFloat(p.SOGKts),
			csvFloat(p.AnchorDistanceM),
		})
	}
	cw.Flush()
}

func (s *Server) handleQueryLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	logs, err := s.store.QueryLogs(
		r.Context(),
		q.Get("vessel_id"),
		q.Get("level"),
		q.Get("q"),
		parseIntClamp(q.Get("limit"), 200, 1, 2000),
	)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"logs": logs})
}

type createLogRequest struct {
	VesselID string         `json:"vessel_id"`
	Level    string         `json:"level"`
	Source   string         `json:"source"`
	Message  string         `json:"message"`
	Extra    map[string]any `json:"extra"`
}

func (s *Server) handlePostLog(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
	ct := strings.ToLower(r.Header.Get("Content-Type"))

	req := createLogRequest{
		VesselID: firstNonEmpty(r.URL.Query().Get("vessel_id"), r.URL.Query().Get("vessel"), s.cfg.DefaultVesselID),
		Level:    firstNonEmpty(r.URL.Query().Get("level"), "info"),
		Source:   firstNonEmpty(r.URL.Query().Get("source"), "log-api"),
	}

	if strings.Contains(ct, "application/json") {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid log JSON")
			return
		}
		if req.VesselID == "" {
			req.VesselID = s.cfg.DefaultVesselID
		}
	} else {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "failed reading body")
			return
		}
		req.Message = strings.TrimSpace(string(raw))
	}

	if strings.TrimSpace(req.Message) == "" {
		writeJSONError(w, http.StatusBadRequest, "message is required")
		return
	}

	entry, err := s.store.InsertLog(r.Context(), req.VesselID, req.Level, req.Source, req.Message, clientIP(r), req.Extra, s.nowFn())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.hub.Broadcast("log", entry)
	writeJSON(w, http.StatusCreated, entry)
}

func (s *Server) handleExportLogsCSV(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	logs, err := s.store.QueryLogs(r.Context(), q.Get("vessel_id"), q.Get("level"), q.Get("q"), parseIntClamp(q.Get("limit"), 1000, 1, 2000))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="boatmon-logs.csv"`)
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"id", "created_at", "vessel_id", "level", "source", "remote_addr", "message"})
	for _, l := range logs {
		_ = cw.Write([]string{
			strconv.FormatInt(l.ID, 10),
			l.CreatedAt,
			l.VesselID,
			l.Level,
			l.Source,
			l.RemoteAddr,
			l.Message,
		})
	}
	cw.Flush()
}

func (s *Server) handleImportLegacyLog(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<20)
	vesselID := firstNonEmpty(r.URL.Query().Get("vessel_id"), s.cfg.DefaultVesselID)
	count, err := s.store.ImportLegacyLog(r.Context(), vesselID, r.Body)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if sum, err := s.buildSummary(r.Context()); err == nil {
		s.hub.Broadcast("snapshot", sum)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"imported":  count,
		"vessel_id": sanitizeVesselID(vesselID),
	})
}

func (s *Server) handleListAlerts(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	alerts, err := s.store.ListAlerts(
		r.Context(),
		q.Get("vessel_id"),
		firstNonEmpty(q.Get("status"), "active"),
		parseIntClamp(q.Get("limit"), 100, 1, 500),
	)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"alerts": alerts})
}

func (s *Server) handleAlertAction(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid alert id")
		return
	}
	action := r.PathValue("action")
	updated, err := s.store.UpdateAlertStatus(r.Context(), id, action, s.nowFn())
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.hub.Broadcast("alert", updated)
	if sum, err := s.buildSummary(r.Context()); err == nil {
		s.hub.Broadcast("snapshot", sum)
	}
	writeJSON(w, http.StatusOK, updated)
}

type simulateRequest struct {
	VesselID   string `json:"vessel_id"`
	VesselName string `json:"vessel_name"`
	Scenario   string `json:"scenario"`
}

// handleSimulate seeds realistic telemetry frames so operators can verify gauges, sparklines, anchor watch, and alerts.
func (s *Server) handleSimulate(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	var req simulateRequest
	_ = json.NewDecoder(r.Body).Decode(&req)
	vesselID := sanitizeVesselID(firstNonEmpty(req.VesselID, s.cfg.DefaultVesselID))
	vesselName := firstNonEmpty(req.VesselName, "S/V Wanderer")
	scenario := strings.ToLower(firstNonEmpty(req.Scenario, "nominal"))

	now := s.nowFn()
	baseLat := 41.4882
	baseLon := -71.3215 // Newport Harbor anchorage

	makePtrF := func(v float64) *float64 { return &v }
	makePtrB := func(v bool) *bool { return &v }
	makePtrI := func(v int) *int { return &v }

	var lastRes IngestResult
	var err error

	switch scenario {
	case "history", "cruise_history":
		// Seed 24 telemetry samples across the past 2 hours + anchor watch.
		rule, _ := s.store.GetThresholds(r.Context(), vesselID)
		rule.AnchorLat = makePtrF(baseLat)
		rule.AnchorLon = makePtrF(baseLon)
		rule.AnchorRadiusM = 45.0
		rule.AnchorEnabled = true
		_, _ = s.store.UpsertThresholds(r.Context(), rule)

		for i := 23; i >= 0; i-- {
			sampleTime := now.Add(-time.Duration(i*5) * time.Minute)
			angle := float64(23-i) * 0.28
			lat := baseLat + 0.00012*math.Sin(angle)
			lon := baseLon + 0.00015*math.Cos(angle)
			volts := 12.65 + 0.45*math.Sin(float64(23-i)*0.22)
			amps := 2.4 * math.Sin(float64(23-i)*0.22)
			cabT := 21.0 + 1.8*math.Sin(float64(23-i)*0.18)
			engT := 27.5 + 2.2*math.Cos(float64(23-i)*0.15)
			wind := 9.0 + 4.5*math.Abs(math.Sin(angle))
			baro := 1015.2 + 1.6*math.Cos(angle*0.5)
			cycles := 0
			if i == 11 {
				cycles = 1
			}
			in := TelemetryInput{
				VesselID:        vesselID,
				VesselName:      vesselName,
				RecordedAt:      sampleTime.UTC().Format(time.RFC3339),
				Source:          "nmea-sim",
				HouseBatteryV:   makePtrF(math.Round(volts*100) / 100),
				StarterBatteryV: makePtrF(12.88),
				BatteryCurrentA: makePtrF(math.Round(amps*10) / 10),
				ShorePower:      makePtrB(true),
				BilgeActive:     makePtrB(false),
				BilgeCycles:     makePtrI(cycles),
				HighWaterAlarm:  makePtrB(false),
				CabinTempC:      makePtrF(math.Round(cabT*10) / 10),
				EngineTempC:     makePtrF(math.Round(engT*10) / 10),
				WaterTempC:      makePtrF(16.4),
				HumidityPct:     makePtrF(61.0),
				BarometerHPa:    makePtrF(math.Round(baro*10) / 10),
				WindSpeedKts:    makePtrF(math.Round(wind*10) / 10),
				WaterTankPct:    makePtrF(78.0),
				FuelTankPct:     makePtrF(84.0),
				Lat:             makePtrF(lat),
				Lon:             makePtrF(lon),
				SOGKts:          makePtrF(0.1),
				HeadingDeg:      makePtrF(math.Mod(185+angle*15, 360)),
				RSSIDBm:         makePtrI(-61),
			}
			lastRes, err = s.store.Ingest(r.Context(), s.cfg, in, clientIP(r), now)
			if err != nil {
				writeJSONError(w, http.StatusInternalServerError, err.Error())
				return
			}
		}
		if sum, sErr := s.buildSummary(r.Context()); sErr == nil {
			s.hub.Broadcast("snapshot", sum)
		}
		writeJSON(w, http.StatusOK, lastRes)
		return

	case "low_battery":
		lastRes, err = s.ingestAndBroadcast(r.Context(), TelemetryInput{
			VesselID:        vesselID,
			VesselName:      vesselName,
			Source:          "victron-bmv",
			HouseBatteryV:   makePtrF(11.55),
			BatteryCurrentA: makePtrF(-8.4),
			ShorePower:      makePtrB(false),
			Message:         "House bank voltage sagging under load (11.55V)",
			Level:           "warn",
		}, clientIP(r))

	case "bilge_spike":
		lastRes, err = s.ingestAndBroadcast(r.Context(), TelemetryInput{
			VesselID:    vesselID,
			VesselName:  vesselName,
			Source:      "esp32-bilge",
			BilgeActive: makePtrB(true),
			BilgeCycles: makePtrI(7),
			Message:     "Rapid bilge pump cycling detected (7 cycles)",
			Level:       "critical",
		}, clientIP(r))

	case "anchor_drag":
		rule, _ := s.store.GetThresholds(r.Context(), vesselID)
		if rule.AnchorLat == nil || rule.AnchorLon == nil {
			rule.AnchorLat = makePtrF(baseLat)
			rule.AnchorLon = makePtrF(baseLon)
		}
		rule.AnchorRadiusM = 45.0
		rule.AnchorEnabled = true
		_, _ = s.store.UpsertThresholds(r.Context(), rule)

		// ~82m south-east of anchor drop.
		dragLat := *rule.AnchorLat - 0.00058
		dragLon := *rule.AnchorLon + 0.00055
		lastRes, err = s.ingestAndBroadcast(r.Context(), TelemetryInput{
			VesselID:     vesselID,
			VesselName:   vesselName,
			Source:       "gps-anchor-watch",
			Lat:          makePtrF(dragLat),
			Lon:          makePtrF(dragLon),
			SOGKts:       makePtrF(1.4),
			WindSpeedKts: makePtrF(26.5),
			Message:      "GPS position drifted outside 45m swing circle",
			Level:        "critical",
		}, clientIP(r))

	default: // "nominal" / "recover"
		rule, _ := s.store.GetThresholds(r.Context(), vesselID)
		lat := baseLat + 0.00008
		lon := baseLon + 0.00007
		if rule.AnchorLat != nil && rule.AnchorLon != nil {
			lat = *rule.AnchorLat + 0.00008
			lon = *rule.AnchorLon + 0.00007
		}
		lastRes, err = s.ingestAndBroadcast(r.Context(), TelemetryInput{
			VesselID:        vesselID,
			VesselName:      vesselName,
			Source:          "esp32-gateway",
			HouseBatteryV:   makePtrF(13.32),
			StarterBatteryV: makePtrF(12.95),
			BatteryCurrentA: makePtrF(4.1),
			ShorePower:      makePtrB(true),
			BilgeActive:     makePtrB(false),
			HighWaterAlarm:  makePtrB(false),
			CabinTempC:      makePtrF(21.4),
			EngineTempC:     makePtrF(28.0),
			WaterTempC:      makePtrF(16.5),
			HumidityPct:     makePtrF(57.0),
			BarometerHPa:    makePtrF(1016.8),
			WindSpeedKts:    makePtrF(8.2),
			WaterTankPct:    makePtrF(78.0),
			FuelTankPct:     makePtrF(84.0),
			Lat:             makePtrF(lat),
			Lon:             makePtrF(lon),
			SOGKts:          makePtrF(0.0),
			HeadingDeg:      makePtrF(192.0),
			RSSIDBm:         makePtrI(-59),
			Message:         "All shipboard systems nominal — float charge active",
			Level:           "info",
		}, clientIP(r))
	}

	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, lastRes)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(true)
	_ = enc.Encode(payload)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{
		"error": msg,
	})
}

func parseIntClamp(raw string, def, minVal, maxVal int) int {
	if strings.TrimSpace(raw) == "" {
		return def
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return def
	}
	if n < minVal {
		return minVal
	}
	if n > maxVal {
		return maxVal
	}
	return n
}

func csvFloat(p *float64) string {
	if p == nil {
		return ""
	}
	return strconv.FormatFloat(*p, 'f', -1, 64)
}

func csvBool(p *bool) string {
	if p == nil {
		return ""
	}
	if *p {
		return "true"
	}
	return "false"
}

func csvInt(p *int) string {
	if p == nil {
		return ""
	}
	return strconv.Itoa(*p)
}
