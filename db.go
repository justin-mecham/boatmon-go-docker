package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type Store struct {
	db              *sql.DB
	defaultStaleSec int
}

func OpenStore(dbPath string, defaultStaleSec int) (*Store, error) {
	if dbPath != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			return nil, fmt.Errorf("create data dir: %w", err)
		}
	}

	dsn := dbPath
	if dbPath != ":memory:" && !strings.Contains(dbPath, "?") {
		dsn = fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)", filepath.ToSlash(dbPath))
	}

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// Single serialized connection pool prevents SQLITE_BUSY under concurrent heartbeats in pure-Go SQLite.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	s := &Store{db: db, defaultStaleSec: defaultStaleSec}
	if err := s.initSchema(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

func (s *Store) initSchema() error {
	stmts := []string{
		`PRAGMA journal_mode = WAL;`,
		`PRAGMA synchronous = NORMAL;`,
		`PRAGMA busy_timeout = 5000;`,
		`PRAGMA foreign_keys = ON;`,
		`CREATE TABLE IF NOT EXISTS vessels (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			last_seen_at TEXT NOT NULL,
			heartbeat_count INTEGER NOT NULL DEFAULT 0,
			last_source TEXT NOT NULL DEFAULT 'http',
			last_remote_addr TEXT NOT NULL DEFAULT '',
			last_message TEXT NOT NULL DEFAULT '',
			house_battery_v REAL,
			starter_battery_v REAL,
			battery_current_a REAL,
			shore_power INTEGER,
			bilge_active INTEGER,
			bilge_cycles_total INTEGER NOT NULL DEFAULT 0,
			high_water_alarm INTEGER,
			cabin_temp_c REAL,
			engine_temp_c REAL,
			water_temp_c REAL,
			humidity_pct REAL,
			barometer_hpa REAL,
			wind_speed_kts REAL,
			water_tank_pct REAL,
			fuel_tank_pct REAL,
			lat REAL,
			lon REAL,
			sog_kts REAL,
			cog_deg REAL,
			heading_deg REAL,
			rssi_dbm INTEGER,
			anchor_distance_m REAL,
			extra_json TEXT NOT NULL DEFAULT '{}',
			updated_at TEXT NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS telemetry (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			vessel_id TEXT NOT NULL,
			recorded_at TEXT NOT NULL,
			source TEXT NOT NULL DEFAULT 'http',
			house_battery_v REAL,
			starter_battery_v REAL,
			battery_current_a REAL,
			shore_power INTEGER,
			bilge_active INTEGER,
			bilge_cycles INTEGER,
			high_water_alarm INTEGER,
			cabin_temp_c REAL,
			engine_temp_c REAL,
			water_temp_c REAL,
			humidity_pct REAL,
			barometer_hpa REAL,
			wind_speed_kts REAL,
			water_tank_pct REAL,
			fuel_tank_pct REAL,
			lat REAL,
			lon REAL,
			sog_kts REAL,
			cog_deg REAL,
			heading_deg REAL,
			rssi_dbm INTEGER,
			anchor_distance_m REAL,
			extra_json TEXT NOT NULL DEFAULT '{}'
		);`,
		`CREATE INDEX IF NOT EXISTS idx_telemetry_vessel_time ON telemetry(vessel_id, recorded_at DESC);`,
		`CREATE TABLE IF NOT EXISTS logs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			vessel_id TEXT NOT NULL,
			level TEXT NOT NULL DEFAULT 'info',
			source TEXT NOT NULL DEFAULT 'http',
			message TEXT NOT NULL,
			remote_addr TEXT NOT NULL DEFAULT '',
			extra_json TEXT NOT NULL DEFAULT '{}',
			created_at TEXT NOT NULL
		);`,
		`CREATE INDEX IF NOT EXISTS idx_logs_vessel_time ON logs(vessel_id, created_at DESC);`,
		`CREATE INDEX IF NOT EXISTS idx_logs_level_time ON logs(level, created_at DESC);`,
		`CREATE TABLE IF NOT EXISTS vessel_thresholds (
			vessel_id TEXT PRIMARY KEY,
			stale_seconds INTEGER NOT NULL,
			low_battery_warn_v REAL NOT NULL,
			low_battery_crit_v REAL NOT NULL,
			high_cabin_temp_c REAL NOT NULL,
			high_engine_temp_c REAL NOT NULL,
			max_bilge_cycles_hr INTEGER NOT NULL,
			alert_shore_power_loss INTEGER NOT NULL DEFAULT 1,
			anchor_enabled INTEGER NOT NULL DEFAULT 0,
			anchor_lat REAL,
			anchor_lon REAL,
			anchor_radius_m REAL NOT NULL DEFAULT 45.0,
			updated_at TEXT NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS alerts (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			vessel_id TEXT NOT NULL,
			kind TEXT NOT NULL,
			severity TEXT NOT NULL,
			status TEXT NOT NULL,
			title TEXT NOT NULL,
			detail TEXT NOT NULL,
			value REAL,
			threshold REAL,
			triggered_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			acked_at TEXT NOT NULL DEFAULT '',
			resolved_at TEXT NOT NULL DEFAULT ''
		);`,
		`CREATE INDEX IF NOT EXISTS idx_alerts_vessel_status ON alerts(vessel_id, status, triggered_at DESC);`,
	}

	for _, stmt := range stmts {
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("init schema: %w", err)
		}
	}

	// Additive append-only migrations (idempotent house pattern).
	migrations := []string{
		`ALTER TABLE vessels ADD COLUMN anchor_distance_m REAL`,
		`ALTER TABLE telemetry ADD COLUMN anchor_distance_m REAL`,
	}
	for _, m := range migrations {
		_, _ = s.db.Exec(m)
	}
	return nil
}

func (s *Store) GetThresholds(ctx context.Context, vesselID string) (ThresholdRule, error) {
	def := DefaultThresholds(vesselID, s.defaultStaleSec)
	var r ThresholdRule
	var alertShore, anchorEn int
	var aLat, aLon sql.NullFloat64
	err := s.db.QueryRowContext(ctx, `
		SELECT vessel_id, stale_seconds, low_battery_warn_v, low_battery_crit_v,
		       high_cabin_temp_c, high_engine_temp_c, max_bilge_cycles_hr,
		       alert_shore_power_loss, anchor_enabled, anchor_lat, anchor_lon,
		       anchor_radius_m, updated_at
		FROM vessel_thresholds WHERE vessel_id = ?`, vesselID,
	).Scan(
		&r.VesselID, &r.StaleSeconds, &r.LowBatteryWarnV, &r.LowBatteryCritV,
		&r.HighCabinTempC, &r.HighEngineTempC, &r.MaxBilgeCyclesHr,
		&alertShore, &anchorEn, &aLat, &aLon,
		&r.AnchorRadiusM, &r.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return def, nil
	}
	if err != nil {
		return def, err
	}
	r.AlertShorePowerLoss = alertShore != 0
	r.AnchorEnabled = anchorEn != 0
	if aLat.Valid {
		v := aLat.Float64
		r.AnchorLat = &v
	}
	if aLon.Valid {
		v := aLon.Float64
		r.AnchorLon = &v
	}
	return r, nil
}

func (s *Store) UpsertThresholds(ctx context.Context, rule ThresholdRule) (ThresholdRule, error) {
	rule.VesselID = sanitizeVesselID(rule.VesselID)
	if rule.StaleSeconds < 5 {
		rule.StaleSeconds = 5
	}
	if rule.AnchorRadiusM <= 0 {
		rule.AnchorRadiusM = 45.0
	}
	if rule.MaxBilgeCyclesHr <= 0 {
		rule.MaxBilgeCyclesHr = 6
	}
	rule.UpdatedAt = time.Now().UTC().Format(time.RFC3339)

	_, err := s.db.ExecContext(ctx, `
		INSERT INTO vessel_thresholds (
			vessel_id, stale_seconds, low_battery_warn_v, low_battery_crit_v,
			high_cabin_temp_c, high_engine_temp_c, max_bilge_cycles_hr,
			alert_shore_power_loss, anchor_enabled, anchor_lat, anchor_lon,
			anchor_radius_m, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(vessel_id) DO UPDATE SET
			stale_seconds = excluded.stale_seconds,
			low_battery_warn_v = excluded.low_battery_warn_v,
			low_battery_crit_v = excluded.low_battery_crit_v,
			high_cabin_temp_c = excluded.high_cabin_temp_c,
			high_engine_temp_c = excluded.high_engine_temp_c,
			max_bilge_cycles_hr = excluded.max_bilge_cycles_hr,
			alert_shore_power_loss = excluded.alert_shore_power_loss,
			anchor_enabled = excluded.anchor_enabled,
			anchor_lat = excluded.anchor_lat,
			anchor_lon = excluded.anchor_lon,
			anchor_radius_m = excluded.anchor_radius_m,
			updated_at = excluded.updated_at
	`,
		rule.VesselID, rule.StaleSeconds, rule.LowBatteryWarnV, rule.LowBatteryCritV,
		rule.HighCabinTempC, rule.HighEngineTempC, rule.MaxBilgeCyclesHr,
		boolToInt(rule.AlertShorePowerLoss), boolToInt(rule.AnchorEnabled),
		floatPtrToNull(rule.AnchorLat), floatPtrToNull(rule.AnchorLon),
		rule.AnchorRadiusM, rule.UpdatedAt,
	)
	return rule, err
}

func (s *Store) InsertLog(ctx context.Context, vesselID, level, source, message, remoteAddr string, extra map[string]any, createdAt time.Time) (LogEntry, error) {
	vesselID = sanitizeVesselID(vesselID)
	level = normalizeLogLevel(level)
	if strings.TrimSpace(source) == "" {
		source = "http"
	}
	if strings.TrimSpace(message) == "" {
		message = "Heartbeat received"
	}
	ts := createdAt.UTC().Format(time.RFC3339)
	extraStr := encodeExtra(extra)

	res, err := s.db.ExecContext(ctx, `
		INSERT INTO logs (vessel_id, level, source, message, remote_addr, extra_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, vesselID, level, source, message, remoteAddr, extraStr, ts)
	if err != nil {
		return LogEntry{}, err
	}
	id, _ := res.LastInsertId()
	return LogEntry{
		ID:         id,
		VesselID:   vesselID,
		Level:      level,
		Source:     source,
		Message:    message,
		RemoteAddr: remoteAddr,
		Extra:      extra,
		CreatedAt:  ts,
	}, nil
}

func (s *Store) BilgeCyclesLastHour(ctx context.Context, vesselID string, ref time.Time) (int, error) {
	cutoff := ref.UTC().Add(-1 * time.Hour).Format(time.RFC3339)
	var sum sql.NullInt64
	var activeCount int
	err := s.db.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(CASE WHEN bilge_cycles > 0 THEN bilge_cycles ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN bilge_active = 1 AND (bilge_cycles IS NULL OR bilge_cycles = 0) THEN 1 ELSE 0 END), 0)
		FROM telemetry
		WHERE vessel_id = ? AND recorded_at >= ?
	`, vesselID, cutoff).Scan(&sum, &activeCount)
	if err != nil {
		return 0, err
	}
	total := int(sum.Int64) + activeCount
	return total, nil
}

func (s *Store) ListVessels(ctx context.Context, now time.Time) ([]VesselState, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, last_seen_at, heartbeat_count, last_source, last_remote_addr, last_message,
		       house_battery_v, starter_battery_v, battery_current_a, shore_power, bilge_active,
		       bilge_cycles_total, high_water_alarm, cabin_temp_c, engine_temp_c, water_temp_c,
		       humidity_pct, barometer_hpa, wind_speed_kts, water_tank_pct, fuel_tank_pct,
		       lat, lon, sog_kts, cog_deg, heading_deg, rssi_dbm, anchor_distance_m, extra_json, updated_at
		FROM vessels
		ORDER BY id ASC
	`)
	if err != nil {
		return nil, err
	}
	var rawList []VesselState
	for rows.Next() {
		v, err := scanVesselRow(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		rawList = append(rawList, v)
	}
	rows.Close()

	for i := range rawList {
		if err := s.enrichVesselState(ctx, &rawList[i], now); err != nil {
			return nil, err
		}
	}
	return rawList, nil
}

func (s *Store) GetVessel(ctx context.Context, vesselID string, now time.Time) (VesselState, bool, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, name, last_seen_at, heartbeat_count, last_source, last_remote_addr, last_message,
		       house_battery_v, starter_battery_v, battery_current_a, shore_power, bilge_active,
		       bilge_cycles_total, high_water_alarm, cabin_temp_c, engine_temp_c, water_temp_c,
		       humidity_pct, barometer_hpa, wind_speed_kts, water_tank_pct, fuel_tank_pct,
		       lat, lon, sog_kts, cog_deg, heading_deg, rssi_dbm, anchor_distance_m, extra_json, updated_at
		FROM vessels WHERE id = ?
	`, vesselID)
	v, err := scanVesselRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return VesselState{}, false, nil
	}
	if err != nil {
		return VesselState{}, false, err
	}
	if err := s.enrichVesselState(ctx, &v, now); err != nil {
		return VesselState{}, false, err
	}
	return v, true, nil
}

func (s *Store) DeleteVessel(ctx context.Context, vesselID string) error {
	vesselID = sanitizeVesselID(vesselID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		`DELETE FROM alerts WHERE vessel_id = ?`,
		`DELETE FROM telemetry WHERE vessel_id = ?`,
		`DELETE FROM logs WHERE vessel_id = ?`,
		`DELETE FROM vessel_thresholds WHERE vessel_id = ?`,
		`DELETE FROM vessels WHERE id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, q, vesselID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanVesselRow(sc rowScanner) (VesselState, error) {
	var v VesselState
	var houseV, startV, currA, cabT, engT, watT, hum, baro, wind, watPct, fuelPct, lat, lon, sog, cog, hdg, anchDist sql.NullFloat64
	var shore, bilge, highWater, rssi sql.NullInt64
	var extraJSON string

	err := sc.Scan(
		&v.ID, &v.Name, &v.LastSeenAt, &v.HeartbeatCount, &v.LastSource, &v.LastRemoteAddr, &v.LastMessage,
		&houseV, &startV, &currA, &shore, &bilge,
		&v.BilgeCyclesTotal, &highWater, &cabT, &engT, &watT,
		&hum, &baro, &wind, &watPct, &fuelPct,
		&lat, &lon, &sog, &cog, &hdg, &rssi, &anchDist, &extraJSON, &v.UpdatedAt,
	)
	if err != nil {
		return v, err
	}
	v.HouseBatteryV = nullToFloatPtr(houseV)
	v.StarterBatteryV = nullToFloatPtr(startV)
	v.BatteryCurrentA = nullToFloatPtr(currA)
	v.ShorePower = nullToBoolPtr(shore)
	v.BilgeActive = nullToBoolPtr(bilge)
	v.HighWaterAlarm = nullToBoolPtr(highWater)
	v.CabinTempC = nullToFloatPtr(cabT)
	v.EngineTempC = nullToFloatPtr(engT)
	v.WaterTempC = nullToFloatPtr(watT)
	v.HumidityPct = nullToFloatPtr(hum)
	v.BarometerHPa = nullToFloatPtr(baro)
	v.WindSpeedKts = nullToFloatPtr(wind)
	v.WaterTankPct = nullToFloatPtr(watPct)
	v.FuelTankPct = nullToFloatPtr(fuelPct)
	v.Lat = nullToFloatPtr(lat)
	v.Lon = nullToFloatPtr(lon)
	v.SOGKts = nullToFloatPtr(sog)
	v.COGDeg = nullToFloatPtr(cog)
	v.HeadingDeg = nullToFloatPtr(hdg)
	v.RSSIDBm = nullToIntPtr(rssi)
	v.AnchorDistanceM = nullToFloatPtr(anchDist)
	v.Extra = decodeExtra(extraJSON)
	return v, nil
}

func (s *Store) enrichVesselState(ctx context.Context, v *VesselState, now time.Time) error {
	rules, err := s.GetThresholds(ctx, v.ID)
	if err != nil {
		return err
	}
	v.Thresholds = rules

	lastSeen, err := time.Parse(time.RFC3339, v.LastSeenAt)
	if err != nil {
		lastSeen = now
	}
	ageSec := int64(now.Sub(lastSeen).Seconds())
	if ageSec < 0 {
		ageSec = 0
	}
	v.SecondsSinceSeen = ageSec
	v.Online = ageSec <= int64(rules.StaleSeconds)

	cyclesHr, err := s.BilgeCyclesLastHour(ctx, v.ID, now)
	if err == nil {
		v.BilgeCyclesLastHr = cyclesHr
	}

	var openCount, critCount int
	_ = s.db.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(SUM(CASE WHEN severity = 'critical' THEN 1 ELSE 0 END), 0)
		FROM alerts
		WHERE vessel_id = ? AND status IN ('open', 'acknowledged')
	`, v.ID).Scan(&openCount, &critCount)
	v.OpenAlerts = openCount

	switch {
	case critCount > 0:
		v.Status = "critical"
	case !v.Online:
		v.Status = "offline"
	case openCount > 0:
		v.Status = "warning"
	default:
		v.Status = "nominal"
	}
	return nil
}

func (s *Store) QueryTelemetry(ctx context.Context, vesselID string, since string, limit int) ([]TelemetryPoint, error) {
	if limit <= 0 || limit > 2000 {
		limit = 240
	}
	query := `
		SELECT id, vessel_id, recorded_at, source, house_battery_v, starter_battery_v,
		       battery_current_a, shore_power, bilge_active, bilge_cycles, high_water_alarm,
		       cabin_temp_c, engine_temp_c, water_temp_c, humidity_pct, barometer_hpa,
		       wind_speed_kts, water_tank_pct, fuel_tank_pct, lat, lon, sog_kts, cog_deg,
		       heading_deg, rssi_dbm, anchor_distance_m, extra_json
		FROM telemetry
		WHERE 1=1`
	var args []any
	if vesselID != "" {
		query += ` AND vessel_id = ?`
		args = append(args, sanitizeVesselID(vesselID))
	}
	if since != "" {
		query += ` AND recorded_at >= ?`
		args = append(args, since)
	}
	query += ` ORDER BY recorded_at DESC, id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]TelemetryPoint, 0)
	for rows.Next() {
		var p TelemetryPoint
		var houseV, startV, currA, cabT, engT, watT, hum, baro, wind, watPct, fuelPct, lat, lon, sog, cog, hdg, anchDist sql.NullFloat64
		var shore, bilge, cycles, highWater, rssi sql.NullInt64
		var extraJSON string
		if err := rows.Scan(
			&p.ID, &p.VesselID, &p.RecordedAt, &p.Source, &houseV, &startV,
			&currA, &shore, &bilge, &cycles, &highWater,
			&cabT, &engT, &watT, &hum, &baro,
			&wind, &watPct, &fuelPct, &lat, &lon, &sog, &cog,
			&hdg, &rssi, &anchDist, &extraJSON,
		); err != nil {
			return nil, err
		}
		p.HouseBatteryV = nullToFloatPtr(houseV)
		p.StarterBatteryV = nullToFloatPtr(startV)
		p.BatteryCurrentA = nullToFloatPtr(currA)
		p.ShorePower = nullToBoolPtr(shore)
		p.BilgeActive = nullToBoolPtr(bilge)
		p.BilgeCycles = nullToIntPtr(cycles)
		p.HighWaterAlarm = nullToBoolPtr(highWater)
		p.CabinTempC = nullToFloatPtr(cabT)
		p.EngineTempC = nullToFloatPtr(engT)
		p.WaterTempC = nullToFloatPtr(watT)
		p.HumidityPct = nullToFloatPtr(hum)
		p.BarometerHPa = nullToFloatPtr(baro)
		p.WindSpeedKts = nullToFloatPtr(wind)
		p.WaterTankPct = nullToFloatPtr(watPct)
		p.FuelTankPct = nullToFloatPtr(fuelPct)
		p.Lat = nullToFloatPtr(lat)
		p.Lon = nullToFloatPtr(lon)
		p.SOGKts = nullToFloatPtr(sog)
		p.COGDeg = nullToFloatPtr(cog)
		p.HeadingDeg = nullToFloatPtr(hdg)
		p.RSSIDBm = nullToIntPtr(rssi)
		p.AnchorDistanceM = nullToFloatPtr(anchDist)
		p.Extra = decodeExtra(extraJSON)
		out = append(out, p)
	}
	return out, nil
}

func (s *Store) QueryLogs(ctx context.Context, vesselID, level, search string, limit int) ([]LogEntry, error) {
	if limit <= 0 || limit > 2000 {
		limit = 200
	}
	query := `SELECT id, vessel_id, level, source, message, remote_addr, extra_json, created_at FROM logs WHERE 1=1`
	var args []any
	if vesselID != "" {
		query += ` AND vessel_id = ?`
		args = append(args, sanitizeVesselID(vesselID))
	}
	if level != "" && level != "all" {
		query += ` AND level = ?`
		args = append(args, normalizeLogLevel(level))
	}
	if search != "" {
		query += ` AND (message LIKE ? OR source LIKE ?)`
		pat := "%" + search + "%"
		args = append(args, pat, pat)
	}
	query += ` ORDER BY created_at DESC, id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]LogEntry, 0)
	for rows.Next() {
		var e LogEntry
		var extraJSON string
		if err := rows.Scan(&e.ID, &e.VesselID, &e.Level, &e.Source, &e.Message, &e.RemoteAddr, &extraJSON, &e.CreatedAt); err != nil {
			return nil, err
		}
		e.Extra = decodeExtra(extraJSON)
		out = append(out, e)
	}
	return out, nil
}

func (s *Store) Counts(ctx context.Context) (heartbeats, logsCount, telemetryCount int64, err error) {
	_ = s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(heartbeat_count), 0) FROM vessels`).Scan(&heartbeats)
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM logs`).Scan(&logsCount)
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM telemetry`).Scan(&telemetryCount)
	return
}

func (s *Store) PruneOldRecords(ctx context.Context, retentionDays, maxLogRows int, now time.Time) error {
	if retentionDays > 0 {
		cutoff := now.UTC().AddDate(0, 0, -retentionDays).Format(time.RFC3339)
		if _, err := s.db.ExecContext(ctx, `DELETE FROM telemetry WHERE recorded_at < ?`, cutoff); err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, `DELETE FROM logs WHERE created_at < ?`, cutoff); err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, `DELETE FROM alerts WHERE status = 'resolved' AND resolved_at != '' AND resolved_at < ?`, cutoff); err != nil {
			return err
		}
	}
	if maxLogRows > 0 {
		_, _ = s.db.ExecContext(ctx, `
			DELETE FROM logs WHERE id NOT IN (
				SELECT id FROM logs ORDER BY id DESC LIMIT ?
			)
		`, maxLogRows)
	}
	return nil
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func boolPtrToNull(p *bool) sql.NullInt64 {
	if p == nil {
		return sql.NullInt64{}
	}
	if *p {
		return sql.NullInt64{Int64: 1, Valid: true}
	}
	return sql.NullInt64{Int64: 0, Valid: true}
}

func floatPtrToNull(p *float64) sql.NullFloat64 {
	if p == nil {
		return sql.NullFloat64{}
	}
	return sql.NullFloat64{Float64: *p, Valid: true}
}

func intPtrToNull(p *int) sql.NullInt64 {
	if p == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(*p), Valid: true}
}

func nullToFloatPtr(n sql.NullFloat64) *float64 {
	if !n.Valid {
		return nil
	}
	v := n.Float64
	return &v
}

func nullToBoolPtr(n sql.NullInt64) *bool {
	if !n.Valid {
		return nil
	}
	v := n.Int64 != 0
	return &v
}

func nullToIntPtr(n sql.NullInt64) *int {
	if !n.Valid {
		return nil
	}
	v := int(n.Int64)
	return &v
}

func encodeExtra(m map[string]any) string {
	if len(m) == 0 {
		return "{}"
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func decodeExtra(raw string) map[string]any {
	if raw == "" || raw == "{}" {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil || len(m) == 0 {
		return nil
	}
	return m
}
