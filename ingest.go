package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

var legacyFileMu sync.Mutex

// HaversineMeters calculates the great-circle distance in meters between two WGS84 coordinates.
func HaversineMeters(lat1, lon1, lat2, lon2 float64) float64 {
	const earthRadiusM = 6371000.0
	dLat := (lat2 - lat1) * math.Pi / 180.0
	dLon := (lon2 - lon1) * math.Pi / 180.0
	rLat1 := lat1 * math.Pi / 180.0
	rLat2 := lat2 * math.Pi / 180.0

	a := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(rLat1)*math.Cos(rLat2)*math.Sin(dLon/2)*math.Sin(dLon/2)
	c := 2 * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))
	return earthRadiusM * c
}

// IngestResult bundles everything produced by a heartbeat or telemetry ingest call.
type IngestResult struct {
	Vessel        VesselState     `json:"vessel"`
	Telemetry     *TelemetryPoint `json:"telemetry,omitempty"`
	Log           LogEntry        `json:"log"`
	ChangedAlerts []Alert         `json:"changed_alerts,omitempty"`
}

func (s *Store) Ingest(ctx context.Context, cfg Config, in TelemetryInput, remoteAddr string, now time.Time) (IngestResult, error) {
	vesselID := sanitizeVesselID(in.VesselID)
	if in.VesselID == "" {
		vesselID = cfg.DefaultVesselID
	}
	vesselName := strings.TrimSpace(in.VesselName)

	recordedAt := now.UTC()
	if in.RecordedAt != "" {
		if parsed, err := time.Parse(time.RFC3339, in.RecordedAt); err == nil {
			recordedAt = parsed.UTC()
		}
	}
	tsStr := recordedAt.Format(time.RFC3339)

	// Validate coordinates if provided.
	if in.Lat != nil && (*in.Lat < -90 || *in.Lat > 90) {
		return IngestResult{}, fmt.Errorf("latitude out of range [-90, 90]")
	}
	if in.Lon != nil && (*in.Lon < -180 || *in.Lon > 180) {
		return IngestResult{}, fmt.Errorf("longitude out of range [-180, 180]")
	}

	existing, exists, err := s.GetVessel(ctx, vesselID, now)
	if err != nil {
		return IngestResult{}, err
	}
	if vesselName == "" {
		if exists && existing.Name != "" {
			vesselName = existing.Name
		} else if vesselID == cfg.DefaultVesselID {
			vesselName = cfg.DefaultVesselName
		} else {
			vesselName = strings.ToUpper(vesselID)
		}
	}

	rules, err := s.GetThresholds(ctx, vesselID)
	if err != nil {
		return IngestResult{}, err
	}
	if !exists {
		_, _ = s.UpsertThresholds(ctx, rules)
	}

	// Merge partial sensor telemetry with previous known vessel values.
	mergedHouseV := pickFloat(in.HouseBatteryV, existing.HouseBatteryV)
	mergedStartV := pickFloat(in.StarterBatteryV, existing.StarterBatteryV)
	mergedCurrA := pickFloat(in.BatteryCurrentA, existing.BatteryCurrentA)
	mergedShore := pickBool(in.ShorePower, existing.ShorePower)
	mergedBilge := pickBool(in.BilgeActive, existing.BilgeActive)
	mergedHighWater := pickBool(in.HighWaterAlarm, existing.HighWaterAlarm)
	mergedCabinT := pickFloat(in.CabinTempC, existing.CabinTempC)
	mergedEngineT := pickFloat(in.EngineTempC, existing.EngineTempC)
	mergedWaterT := pickFloat(in.WaterTempC, existing.WaterTempC)
	mergedHum := pickFloat(in.HumidityPct, existing.HumidityPct)
	mergedBaro := pickFloat(in.BarometerHPa, existing.BarometerHPa)
	mergedWind := pickFloat(in.WindSpeedKts, existing.WindSpeedKts)
	mergedWaterPct := pickFloat(in.WaterTankPct, existing.WaterTankPct)
	mergedFuelPct := pickFloat(in.FuelTankPct, existing.FuelTankPct)
	mergedLat := pickFloat(in.Lat, existing.Lat)
	mergedLon := pickFloat(in.Lon, existing.Lon)
	mergedSOG := pickFloat(in.SOGKts, existing.SOGKts)
	mergedCOG := pickFloat(in.COGDeg, existing.COGDeg)
	mergedHdg := pickFloat(in.HeadingDeg, existing.HeadingDeg)
	mergedRSSI := pickInt(in.RSSIDBm, existing.RSSIDBm)

	var anchorDist *float64
	if rules.AnchorEnabled && rules.AnchorLat != nil && rules.AnchorLon != nil && mergedLat != nil && mergedLon != nil {
		d := HaversineMeters(*rules.AnchorLat, *rules.AnchorLon, *mergedLat, *mergedLon)
		anchorDist = &d
	}

	bilgeDelta := int64(0)
	if in.BilgeCycles != nil && *in.BilgeCycles > 0 {
		bilgeDelta = int64(*in.BilgeCycles)
	} else if in.BilgeActive != nil && *in.BilgeActive && (existing.BilgeActive == nil || !*existing.BilgeActive) {
		bilgeDelta = 1
	}

	mergedExtra := make(map[string]any)
	for k, v := range existing.Extra {
		mergedExtra[k] = v
	}
	for k, v := range in.Extra {
		mergedExtra[k] = v
	}

	source := strings.TrimSpace(in.Source)
	if source == "" {
		source = "http-heartbeat"
	}
	msg := strings.TrimSpace(in.Message)
	if msg == "" {
		msg = summarizeTelemetryMessage(in)
	}

	lastSeen := tsStr
	if exists && existing.LastSeenAt > tsStr {
		lastSeen = existing.LastSeenAt
	}

	_, err = s.db.ExecContext(ctx, `
		INSERT INTO vessels (
			id, name, last_seen_at, heartbeat_count, last_source, last_remote_addr, last_message,
			house_battery_v, starter_battery_v, battery_current_a, shore_power, bilge_active,
			bilge_cycles_total, high_water_alarm, cabin_temp_c, engine_temp_c, water_temp_c,
			humidity_pct, barometer_hpa, wind_speed_kts, water_tank_pct, fuel_tank_pct,
			lat, lon, sog_kts, cog_deg, heading_deg, rssi_dbm, anchor_distance_m, extra_json, updated_at
		) VALUES (
			?, ?, ?, 1, ?, ?, ?,
			?, ?, ?, ?, ?,
			?, ?, ?, ?, ?,
			?, ?, ?, ?, ?,
			?, ?, ?, ?, ?, ?, ?, ?, ?
		)
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name,
			last_seen_at = excluded.last_seen_at,
			heartbeat_count = vessels.heartbeat_count + 1,
			last_source = excluded.last_source,
			last_remote_addr = excluded.last_remote_addr,
			last_message = excluded.last_message,
			house_battery_v = excluded.house_battery_v,
			starter_battery_v = excluded.starter_battery_v,
			battery_current_a = excluded.battery_current_a,
			shore_power = excluded.shore_power,
			bilge_active = excluded.bilge_active,
			bilge_cycles_total = vessels.bilge_cycles_total + ?,
			high_water_alarm = excluded.high_water_alarm,
			cabin_temp_c = excluded.cabin_temp_c,
			engine_temp_c = excluded.engine_temp_c,
			water_temp_c = excluded.water_temp_c,
			humidity_pct = excluded.humidity_pct,
			barometer_hpa = excluded.barometer_hpa,
			wind_speed_kts = excluded.wind_speed_kts,
			water_tank_pct = excluded.water_tank_pct,
			fuel_tank_pct = excluded.fuel_tank_pct,
			lat = excluded.lat,
			lon = excluded.lon,
			sog_kts = excluded.sog_kts,
			cog_deg = excluded.cog_deg,
			heading_deg = excluded.heading_deg,
			rssi_dbm = excluded.rssi_dbm,
			anchor_distance_m = excluded.anchor_distance_m,
			extra_json = excluded.extra_json,
			updated_at = excluded.updated_at
	`,
		vesselID, vesselName, lastSeen, source, remoteAddr, msg,
		floatPtrToNull(mergedHouseV), floatPtrToNull(mergedStartV), floatPtrToNull(mergedCurrA),
		boolPtrToNull(mergedShore), boolPtrToNull(mergedBilge),
		bilgeDelta, boolPtrToNull(mergedHighWater), floatPtrToNull(mergedCabinT),
		floatPtrToNull(mergedEngineT), floatPtrToNull(mergedWaterT),
		floatPtrToNull(mergedHum), floatPtrToNull(mergedBaro), floatPtrToNull(mergedWind),
		floatPtrToNull(mergedWaterPct), floatPtrToNull(mergedFuelPct),
		floatPtrToNull(mergedLat), floatPtrToNull(mergedLon), floatPtrToNull(mergedSOG),
		floatPtrToNull(mergedCOG), floatPtrToNull(mergedHdg), intPtrToNull(mergedRSSI),
		floatPtrToNull(anchorDist), encodeExtra(mergedExtra), now.UTC().Format(time.RFC3339),
		bilgeDelta,
	)
	if err != nil {
		return IngestResult{}, err
	}

	var telPoint *TelemetryPoint
	if hasSensorFields(in) {
		res, err := s.db.ExecContext(ctx, `
			INSERT INTO telemetry (
				vessel_id, recorded_at, source, house_battery_v, starter_battery_v,
				battery_current_a, shore_power, bilge_active, bilge_cycles, high_water_alarm,
				cabin_temp_c, engine_temp_c, water_temp_c, humidity_pct, barometer_hpa,
				wind_speed_kts, water_tank_pct, fuel_tank_pct, lat, lon, sog_kts, cog_deg,
				heading_deg, rssi_dbm, anchor_distance_m, extra_json
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			vesselID, tsStr, source,
			floatPtrToNull(mergedHouseV), floatPtrToNull(mergedStartV),
			floatPtrToNull(mergedCurrA), boolPtrToNull(mergedShore), boolPtrToNull(mergedBilge),
			intPtrToNull(in.BilgeCycles), boolPtrToNull(mergedHighWater),
			floatPtrToNull(mergedCabinT), floatPtrToNull(mergedEngineT), floatPtrToNull(mergedWaterT),
			floatPtrToNull(mergedHum), floatPtrToNull(mergedBaro),
			floatPtrToNull(mergedWind), floatPtrToNull(mergedWaterPct), floatPtrToNull(mergedFuelPct),
			floatPtrToNull(mergedLat), floatPtrToNull(mergedLon), floatPtrToNull(mergedSOG),
			floatPtrToNull(mergedCOG), floatPtrToNull(mergedHdg), intPtrToNull(mergedRSSI),
			floatPtrToNull(anchorDist), encodeExtra(in.Extra),
		)
		if err != nil {
			return IngestResult{}, err
		}
		tid, _ := res.LastInsertId()
		telPoint = &TelemetryPoint{
			ID:              tid,
			VesselID:        vesselID,
			RecordedAt:      tsStr,
			Source:          source,
			HouseBatteryV:   mergedHouseV,
			StarterBatteryV: mergedStartV,
			BatteryCurrentA: mergedCurrA,
			ShorePower:      mergedShore,
			BilgeActive:     mergedBilge,
			BilgeCycles:     in.BilgeCycles,
			HighWaterAlarm:  mergedHighWater,
			CabinTempC:      mergedCabinT,
			EngineTempC:     mergedEngineT,
			WaterTempC:      mergedWaterT,
			HumidityPct:     mergedHum,
			BarometerHPa:    mergedBaro,
			WindSpeedKts:    mergedWind,
			WaterTankPct:    mergedWaterPct,
			FuelTankPct:     mergedFuelPct,
			Lat:             mergedLat,
			Lon:             mergedLon,
			SOGKts:          mergedSOG,
			COGDeg:          mergedCOG,
			HeadingDeg:      mergedHdg,
			RSSIDBm:         mergedRSSI,
			AnchorDistanceM: anchorDist,
			Extra:           in.Extra,
		}
	}

	lvl := in.Level
	if lvl == "" {
		if in.HighWaterAlarm != nil && *in.HighWaterAlarm {
			lvl = "critical"
		} else {
			lvl = "info"
		}
	}
	logEntry, err := s.InsertLog(ctx, vesselID, lvl, source, msg, remoteAddr, in.Extra, recordedAt)
	if err != nil {
		return IngestResult{}, err
	}

	if cfg.LegacyLogPath != "" {
		appendLegacyLogLine(cfg.LegacyLogPath, recordedAt)
	}

	updatedVessel, _, err := s.GetVessel(ctx, vesselID, now)
	if err != nil {
		return IngestResult{}, err
	}
	changedAlerts, err := s.EvaluateVesselAlerts(ctx, updatedVessel, now)
	if err != nil {
		return IngestResult{}, err
	}
	if len(changedAlerts) > 0 {
		updatedVessel, _, _ = s.GetVessel(ctx, vesselID, now)
	}

	return IngestResult{
		Vessel:        updatedVessel,
		Telemetry:     telPoint,
		Log:           logEntry,
		ChangedAlerts: changedAlerts,
	}, nil
}

// appendLegacyLogLine thread-safely mirrors the 2016 logfile format when LEGACY_LOG_PATH is configured.
func appendLegacyLogLine(path string, t time.Time) {
	legacyFileMu.Lock()
	defer legacyFileMu.Unlock()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o640)
	if err != nil {
		return
	}
	defer f.Close()
	utc := t.UTC()
	_, _ = fmt.Fprintf(f, "%s %s\n", utc.Format("2006/01/02 15:04:05"), utc.Format(time.RFC1123))
}

// ParseTelemetryRequest decodes JSON, form, or URL query parameters into TelemetryInput.
func ParseTelemetryRequest(r *http.Request) (TelemetryInput, error) {
	var in TelemetryInput
	q := r.URL.Query()

	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if r.Method == http.MethodPost || r.Method == http.MethodPut {
		if strings.Contains(ct, "application/json") {
			body, err := io.ReadAll(io.LimitReader(r.Body, (1<<20)+1))
			if err != nil {
				return in, err
			}
			if len(body) > 1<<20 {
				return in, fmt.Errorf("payload exceeds 1 MiB limit")
			}
			if len(bytes.TrimSpace(body)) > 0 {
				if err := json.Unmarshal(body, &in); err != nil {
					return in, fmt.Errorf("invalid JSON payload: %w", err)
				}
			}
		} else if strings.Contains(ct, "application/x-www-form-urlencoded") {
			if err := r.ParseForm(); err == nil {
				for k, vals := range r.PostForm {
					if len(vals) > 0 && q.Get(k) == "" {
						q.Set(k, vals[0])
					}
				}
			}
		} else if strings.Contains(ct, "text/plain") {
			body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
			if err == nil && len(strings.TrimSpace(string(body))) > 0 {
				in.Message = strings.TrimSpace(string(body))
			}
		}
	}

	// Overlay convenient query-parameter aliases for microcontroller GET/POST pings.
	if in.VesselID == "" {
		in.VesselID = firstNonEmpty(q.Get("vessel_id"), q.Get("vessel"), q.Get("boat"))
	}
	if in.VesselName == "" {
		in.VesselName = firstNonEmpty(q.Get("vessel_name"), q.Get("name"))
	}
	if in.Source == "" {
		in.Source = q.Get("source")
	}
	if in.Level == "" {
		in.Level = q.Get("level")
	}
	if in.Message == "" {
		in.Message = firstNonEmpty(q.Get("message"), q.Get("msg"))
	}
	if in.RecordedAt == "" {
		in.RecordedAt = q.Get("recorded_at")
	}

	applyQueryFloat(&in.HouseBatteryV, q.Get("house_battery_v"), q.Get("battery_v"), q.Get("v"), q.Get("volts"))
	applyQueryFloat(&in.StarterBatteryV, q.Get("starter_battery_v"), q.Get("start_v"))
	applyQueryFloat(&in.BatteryCurrentA, q.Get("battery_current_a"), q.Get("amps"), q.Get("a"))
	applyQueryBool(&in.ShorePower, q.Get("shore_power"), q.Get("shore"))
	applyQueryBool(&in.BilgeActive, q.Get("bilge_active"), q.Get("bilge"))
	applyQueryInt(&in.BilgeCycles, q.Get("bilge_cycles"), q.Get("cycles"))
	applyQueryBool(&in.HighWaterAlarm, q.Get("high_water_alarm"), q.Get("high_water"))
	applyQueryFloat(&in.CabinTempC, q.Get("cabin_temp_c"), q.Get("temp_c"), q.Get("temp"))
	applyQueryFloat(&in.EngineTempC, q.Get("engine_temp_c"), q.Get("eng_temp"))
	applyQueryFloat(&in.WaterTempC, q.Get("water_temp_c"), q.Get("sea_temp"))
	applyQueryFloat(&in.HumidityPct, q.Get("humidity_pct"), q.Get("humidity"), q.Get("hum"))
	applyQueryFloat(&in.BarometerHPa, q.Get("barometer_hpa"), q.Get("baro"), q.Get("pressure"))
	applyQueryFloat(&in.WindSpeedKts, q.Get("wind_speed_kts"), q.Get("wind"))
	applyQueryFloat(&in.WaterTankPct, q.Get("water_tank_pct"), q.Get("water_pct"))
	applyQueryFloat(&in.FuelTankPct, q.Get("fuel_tank_pct"), q.Get("fuel_pct"))
	applyQueryFloat(&in.Lat, q.Get("lat"))
	applyQueryFloat(&in.Lon, q.Get("lon"), q.Get("lng"))
	applyQueryFloat(&in.SOGKts, q.Get("sog_kts"), q.Get("sog"))
	applyQueryFloat(&in.COGDeg, q.Get("cog_deg"), q.Get("cog"))
	applyQueryFloat(&in.HeadingDeg, q.Get("heading_deg"), q.Get("hdg"))
	applyQueryInt(&in.RSSIDBm, q.Get("rssi_dbm"), q.Get("rssi"))

	return in, nil
}

// ImportLegacyLog parses 2016 boatmon logfile lines ("2016/08/23 04:54:23 Tue, 23 Aug 2016 04:54:23 UTC").
func (s *Store) ImportLegacyLog(ctx context.Context, vesselID string, r io.Reader) (int, error) {
	vesselID = sanitizeVesselID(vesselID)
	scanner := bufio.NewScanner(r)
	imported := 0
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		ts := time.Now().UTC()
		if len(line) >= 19 {
			if parsed, err := time.Parse("2006/01/02 15:04:05", line[:19]); err == nil {
				ts = parsed.UTC()
			}
		}
		if _, err := s.InsertLog(ctx, vesselID, "info", "legacy-import", line, "", nil, ts); err != nil {
			return imported, err
		}
		imported++
	}
	return imported, scanner.Err()
}

func clientIP(r *http.Request) string {
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		parts := strings.Split(xff, ",")
		return strings.TrimSpace(parts[0])
	}
	if xrip := strings.TrimSpace(r.Header.Get("X-Real-IP")); xrip != "" {
		return xrip
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}

func hasSensorFields(in TelemetryInput) bool {
	return in.HouseBatteryV != nil || in.StarterBatteryV != nil || in.BatteryCurrentA != nil ||
		in.ShorePower != nil || in.BilgeActive != nil || in.BilgeCycles != nil ||
		in.HighWaterAlarm != nil || in.CabinTempC != nil || in.EngineTempC != nil ||
		in.WaterTempC != nil || in.HumidityPct != nil || in.BarometerHPa != nil ||
		in.WindSpeedKts != nil || in.WaterTankPct != nil || in.FuelTankPct != nil ||
		in.Lat != nil || in.Lon != nil || in.SOGKts != nil || in.COGDeg != nil ||
		in.HeadingDeg != nil || in.RSSIDBm != nil || len(in.Extra) > 0
}

func summarizeTelemetryMessage(in TelemetryInput) string {
	var parts []string
	if in.HouseBatteryV != nil {
		parts = append(parts, fmt.Sprintf("bat=%.2fV", *in.HouseBatteryV))
	}
	if in.ShorePower != nil {
		if *in.ShorePower {
			parts = append(parts, "shore=ON")
		} else {
			parts = append(parts, "shore=OFF")
		}
	}
	if in.BilgeActive != nil && *in.BilgeActive {
		parts = append(parts, "bilge=RUNNING")
	}
	if in.CabinTempC != nil {
		parts = append(parts, fmt.Sprintf("cabin=%.1f°C", *in.CabinTempC))
	}
	if in.Lat != nil && in.Lon != nil {
		parts = append(parts, fmt.Sprintf("pos=%.4f,%.4f", *in.Lat, *in.Lon))
	}
	if len(parts) == 0 {
		return "Heartbeat ping"
	}
	return "Telemetry frame (" + strings.Join(parts, " · ") + ")"
}

func pickFloat(next, prev *float64) *float64 {
	if next != nil {
		return next
	}
	return prev
}

func pickBool(next, prev *bool) *bool {
	if next != nil {
		return next
	}
	return prev
}

func pickInt(next, prev *int) *int {
	if next != nil {
		return next
	}
	return prev
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func applyQueryFloat(dst **float64, vals ...string) {
	if *dst != nil {
		return
	}
	raw := firstNonEmpty(vals...)
	if raw == "" {
		return
	}
	if f, err := strconv.ParseFloat(raw, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
		*dst = &f
	}
}

func applyQueryInt(dst **int, vals ...string) {
	if *dst != nil {
		return
	}
	raw := firstNonEmpty(vals...)
	if raw == "" {
		return
	}
	if n, err := strconv.Atoi(raw); err == nil {
		*dst = &n
	}
}

func applyQueryBool(dst **bool, vals ...string) {
	if *dst != nil {
		return
	}
	raw := strings.ToLower(firstNonEmpty(vals...))
	switch raw {
	case "1", "true", "yes", "on":
		v := true
		*dst = &v
	case "0", "false", "no", "off":
		v := false
		*dst = &v
	}
}
