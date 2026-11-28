package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds runtime settings loaded once at startup from environment variables.
type Config struct {
	Port              string
	DataDir           string
	DBPath            string
	PublicDir         string
	DefaultVesselID   string
	DefaultVesselName string
	LegacyRootPing    bool
	LegacyLogPath     string
	IngestToken       string
	StaleSeconds      int
	RetentionDays     int
	MaxLogRows        int
	AlertWebhookURL   string
	APIToken          string
	Version           string
	BuildDate         string
}

func LoadConfig() Config {
	dataDir := envOr("DATA_DIR", "./data")
	dbPath := envOr("DB_PATH", dataDir+"/boatmon.db")
	ver := strings.TrimSpace(readFileOr(".semver", "2.0.0"))
	if ver == "" {
		ver = "2.0.0"
	}

	return Config{
		Port:              envOr("PORT", "80"),
		DataDir:           dataDir,
		DBPath:            dbPath,
		PublicDir:         envOr("PUBLIC_DIR", "./public"),
		DefaultVesselID:   sanitizeVesselID(envOr("DEFAULT_VESSEL_ID", "sv-default")),
		DefaultVesselName: envOr("DEFAULT_VESSEL_NAME", "Primary Vessel"),
		LegacyRootPing:    envBool("LEGACY_ROOT_PING", true),
		LegacyLogPath:     strings.TrimSpace(os.Getenv("LEGACY_LOG_PATH")),
		IngestToken:       strings.TrimSpace(os.Getenv("INGEST_TOKEN")),
		APIToken:          strings.TrimSpace(os.Getenv("API_TOKEN")),
		StaleSeconds:      envInt("STALE_SECONDS", 60),
		RetentionDays:     envInt("RETENTION_DAYS", 90),
		MaxLogRows:        envInt("MAX_LOG_ROWS", 100000),
		AlertWebhookURL:   strings.TrimSpace(os.Getenv("ALERT_WEBHOOK_URL")),
		Version:           ver,
		BuildDate:         envOr("BUILD_DATE", time.Now().UTC().Format(time.RFC3339)),
	}
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return fallback
	}
	return n
}

func envBool(key string, fallback bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch v {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

func readFileOr(path, fallback string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return fallback
	}
	return string(b)
}

func sanitizeVesselID(raw string) string {
	raw = strings.TrimSpace(strings.ToLower(raw))
	if raw == "" {
		return "sv-default"
	}
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else if r == ' ' {
			b.WriteByte('-')
		}
		if b.Len() >= 64 {
			break
		}
	}
	out := strings.Trim(b.String(), "-_.")
	if out == "" {
		return "sv-default"
	}
	return out
}

// TelemetryInput accepts partial or complete telemetry frames via JSON, form, or query params.
// Pointer fields preserve existing vessel state when a sensor sends partial frames.
type TelemetryInput struct {
	VesselID        string         `json:"vessel_id"`
	VesselName      string         `json:"vessel_name"`
	RecordedAt      string         `json:"recorded_at"`
	Source          string         `json:"source"`
	Level           string         `json:"level"`
	Message         string         `json:"message"`
	HouseBatteryV   *float64       `json:"house_battery_v"`
	StarterBatteryV *float64       `json:"starter_battery_v"`
	BatteryCurrentA *float64       `json:"battery_current_a"`
	ShorePower      *bool          `json:"shore_power"`
	BilgeActive     *bool          `json:"bilge_active"`
	BilgeCycles     *int           `json:"bilge_cycles"`
	HighWaterAlarm  *bool          `json:"high_water_alarm"`
	CabinTempC      *float64       `json:"cabin_temp_c"`
	EngineTempC     *float64       `json:"engine_temp_c"`
	WaterTempC      *float64       `json:"water_temp_c"`
	HumidityPct     *float64       `json:"humidity_pct"`
	BarometerHPa    *float64       `json:"barometer_hpa"`
	WindSpeedKts    *float64       `json:"wind_speed_kts"`
	WaterTankPct    *float64       `json:"water_tank_pct"`
	FuelTankPct     *float64       `json:"fuel_tank_pct"`
	Lat             *float64       `json:"lat"`
	Lon             *float64       `json:"lon"`
	SOGKts          *float64       `json:"sog_kts"`
	COGDeg          *float64       `json:"cog_deg"`
	HeadingDeg      *float64       `json:"heading_deg"`
	RSSIDBm         *int           `json:"rssi_dbm"`
	Extra           map[string]any `json:"extra"`
}

// VesselState represents the live merged state of a monitored boat.
type VesselState struct {
	ID                string         `json:"id"`
	Name              string         `json:"name"`
	Online            bool           `json:"online"`
	Status            string         `json:"status"` // nominal, warning, critical, offline
	LastSeenAt        string         `json:"last_seen_at"`
	SecondsSinceSeen  int64          `json:"seconds_since_seen"`
	HeartbeatCount    int64          `json:"heartbeat_count"`
	LastSource        string         `json:"last_source"`
	LastRemoteAddr    string         `json:"last_remote_addr"`
	LastMessage       string         `json:"last_message"`
	HouseBatteryV     *float64       `json:"house_battery_v"`
	StarterBatteryV   *float64       `json:"starter_battery_v"`
	BatteryCurrentA   *float64       `json:"battery_current_a"`
	ShorePower        *bool          `json:"shore_power"`
	BilgeActive       *bool          `json:"bilge_active"`
	BilgeCyclesTotal  int64          `json:"bilge_cycles_total"`
	BilgeCyclesLastHr int            `json:"bilge_cycles_last_hr"`
	HighWaterAlarm    *bool          `json:"high_water_alarm"`
	CabinTempC        *float64       `json:"cabin_temp_c"`
	EngineTempC       *float64       `json:"engine_temp_c"`
	WaterTempC        *float64       `json:"water_temp_c"`
	HumidityPct       *float64       `json:"humidity_pct"`
	BarometerHPa      *float64       `json:"barometer_hpa"`
	WindSpeedKts      *float64       `json:"wind_speed_kts"`
	WaterTankPct      *float64       `json:"water_tank_pct"`
	FuelTankPct       *float64       `json:"fuel_tank_pct"`
	Lat               *float64       `json:"lat"`
	Lon               *float64       `json:"lon"`
	SOGKts            *float64       `json:"sog_kts"`
	COGDeg            *float64       `json:"cog_deg"`
	HeadingDeg        *float64       `json:"heading_deg"`
	RSSIDBm           *int           `json:"rssi_dbm"`
	AnchorDistanceM   *float64       `json:"anchor_distance_m"`
	Extra             map[string]any `json:"extra,omitempty"`
	OpenAlerts        int            `json:"open_alerts"`
	Thresholds        ThresholdRule  `json:"thresholds"`
	UpdatedAt         string         `json:"updated_at"`
}

// TelemetryPoint is a single historical time-series row.
type TelemetryPoint struct {
	ID              int64          `json:"id"`
	VesselID        string         `json:"vessel_id"`
	RecordedAt      string         `json:"recorded_at"`
	Source          string         `json:"source"`
	HouseBatteryV   *float64       `json:"house_battery_v,omitempty"`
	StarterBatteryV *float64       `json:"starter_battery_v,omitempty"`
	BatteryCurrentA *float64       `json:"battery_current_a,omitempty"`
	ShorePower      *bool          `json:"shore_power,omitempty"`
	BilgeActive     *bool          `json:"bilge_active,omitempty"`
	BilgeCycles     *int           `json:"bilge_cycles,omitempty"`
	HighWaterAlarm  *bool          `json:"high_water_alarm,omitempty"`
	CabinTempC      *float64       `json:"cabin_temp_c,omitempty"`
	EngineTempC     *float64       `json:"engine_temp_c,omitempty"`
	WaterTempC      *float64       `json:"water_temp_c,omitempty"`
	HumidityPct     *float64       `json:"humidity_pct,omitempty"`
	BarometerHPa    *float64       `json:"barometer_hpa,omitempty"`
	WindSpeedKts    *float64       `json:"wind_speed_kts,omitempty"`
	WaterTankPct    *float64       `json:"water_tank_pct,omitempty"`
	FuelTankPct     *float64       `json:"fuel_tank_pct,omitempty"`
	Lat             *float64       `json:"lat,omitempty"`
	Lon             *float64       `json:"lon,omitempty"`
	SOGKts          *float64       `json:"sog_kts,omitempty"`
	COGDeg          *float64       `json:"cog_deg,omitempty"`
	HeadingDeg      *float64       `json:"heading_deg,omitempty"`
	RSSIDBm         *int           `json:"rssi_dbm,omitempty"`
	AnchorDistanceM *float64       `json:"anchor_distance_m,omitempty"`
	Extra           map[string]any `json:"extra,omitempty"`
}

// LogEntry represents an event or heartbeat log entry.
type LogEntry struct {
	ID         int64          `json:"id"`
	VesselID   string         `json:"vessel_id"`
	Level      string         `json:"level"`
	Source     string         `json:"source"`
	Message    string         `json:"message"`
	RemoteAddr string         `json:"remote_addr,omitempty"`
	Extra      map[string]any `json:"extra,omitempty"`
	CreatedAt  string         `json:"created_at"`
}

// ThresholdRule configures alerting & anchor-watch rules per vessel.
type ThresholdRule struct {
	VesselID            string   `json:"vessel_id"`
	StaleSeconds        int      `json:"stale_seconds"`
	LowBatteryWarnV     float64  `json:"low_battery_warn_v"`
	LowBatteryCritV     float64  `json:"low_battery_crit_v"`
	HighCabinTempC      float64  `json:"high_cabin_temp_c"`
	HighEngineTempC     float64  `json:"high_engine_temp_c"`
	MaxBilgeCyclesHr    int      `json:"max_bilge_cycles_hr"`
	AlertShorePowerLoss bool     `json:"alert_shore_power_loss"`
	AnchorEnabled       bool     `json:"anchor_enabled"`
	AnchorLat           *float64 `json:"anchor_lat"`
	AnchorLon           *float64 `json:"anchor_lon"`
	AnchorRadiusM       float64  `json:"anchor_radius_m"`
	UpdatedAt           string   `json:"updated_at"`
}

func DefaultThresholds(vesselID string, defaultStaleSec int) ThresholdRule {
	if defaultStaleSec <= 0 {
		defaultStaleSec = 60
	}
	return ThresholdRule{
		VesselID:            vesselID,
		StaleSeconds:        defaultStaleSec,
		LowBatteryWarnV:     12.1,
		LowBatteryCritV:     11.7,
		HighCabinTempC:      40.0,
		HighEngineTempC:     92.0,
		MaxBilgeCyclesHr:    6,
		AlertShorePowerLoss: true,
		AnchorEnabled:       false,
		AnchorRadiusM:       45.0,
		UpdatedAt:           time.Now().UTC().Format(time.RFC3339),
	}
}

// Alert represents an active, acknowledged, or resolved condition.
type Alert struct {
	ID          int64    `json:"id"`
	VesselID    string   `json:"vessel_id"`
	Kind        string   `json:"kind"`
	Severity    string   `json:"severity"` // warning, critical
	Status      string   `json:"status"`   // open, acknowledged, resolved
	Title       string   `json:"title"`
	Detail      string   `json:"detail"`
	Value       *float64 `json:"value,omitempty"`
	Threshold   *float64 `json:"threshold,omitempty"`
	TriggeredAt string   `json:"triggered_at"`
	UpdatedAt   string   `json:"updated_at"`
	AckedAt     string   `json:"acked_at,omitempty"`
	ResolvedAt  string   `json:"resolved_at,omitempty"`
}

// FleetSummary summarizes overall system health for the dashboard header & /api/summary.
type FleetSummary struct {
	Version         string        `json:"version"`
	BuildDate       string        `json:"build_date"`
	UptimeSeconds   int64         `json:"uptime_seconds"`
	AuthEnabled     bool          `json:"auth_enabled"`
	IngestProtected bool          `json:"ingest_protected"`
	TotalVessels    int           `json:"total_vessels"`
	OnlineVessels   int           `json:"online_vessels"`
	OpenAlerts      int           `json:"open_alerts"`
	CriticalAlerts  int           `json:"critical_alerts"`
	TotalHeartbeats int64         `json:"total_heartbeats"`
	TotalLogs       int64         `json:"total_logs"`
	TotalTelemetry  int64         `json:"total_telemetry"`
	Vessels         []VesselState `json:"vessels"`
	ActiveAlerts    []Alert       `json:"active_alerts"`
}

func normalizeLogLevel(lvl string) string {
	switch strings.ToLower(strings.TrimSpace(lvl)) {
	case "debug":
		return "debug"
	case "warn", "warning":
		return "warn"
	case "err", "error":
		return "error"
	case "crit", "critical", "fatal", "alarm":
		return "critical"
	default:
		return "info"
	}
}

func fmtFloat(v float64, prec int) string {
	return fmt.Sprintf("%.*f", prec, v)
}
