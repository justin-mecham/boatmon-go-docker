# BoatMon (`boatmon-go-docker`)

Modernized Go marine telemetry, heartbeat watchdog, GPS anchor-drag monitor, and shipboard event log console — packaged as a minimal, zero-CGO multi-stage container.

Originally created in August 2016 as a lightweight HTTP heartbeat timestamp logger, **BoatMon v2** upgrades the stack to **Go 1.25+ (`net/http` ServeMux)**, **pure-Go SQLite (`modernc.org/sqlite` in WAL mode)**, **Server-Sent Events (SSE)**, an automated **threshold & staleness alert engine**, and a **dark-mode mobile-first bridge console** — while keeping 100% wire compatibility with legacy 2016 HTTP heartbeat pings.

---

## Screenshots

### Bridge Console Overview
Live multi-vessel status, electrical & shore power bank, bilge cycle monitor, polar GPS anchor-watch radar, 2-hour telemetry trend chart, and searchable shipboard log stream:

![BoatMon Bridge Console Overview](docs/screenshots/dashboard-overview.png)

### Active Watchdog Alerts & GPS Anchor Drag Alarm
Automatic hysteresis & staleness alerts (`shore_power_loss`, `low_battery`, `anchor_drag`) with live SSE push, red swing-circle breach visualization, and multi-metric trend tabs:

![BoatMon Active Alerts and Anchor Drag](docs/screenshots/alerts-anchor-watch.png)

### Watchdog Thresholds, Anchor Pin & Mobile View

| Watchdog, Alert & Anchor Rules | Mobile-First Console (iOS / Android) |
|---|---|
| ![Watchdog and Anchor Rules Modal](docs/screenshots/watchdog-rules-modal.png) | ![BoatMon Mobile View](docs/screenshots/mobile-console.png) |

---

## Key Capabilities

- **100% Backward-Compatible Heartbeats**: Headless `GET /` or `GET/POST /heartbeat` pings record vessel heartbeats and return `"logging time"` (`200 OK`), while browsers visiting `/` receive the live dark-mode marine dashboard.
- **Structured Partial Telemetry Ingestion**: Send JSON, form data, or URL query parameters for house/starter battery voltage, net current, AC shore power, bilge pump state & hourly cycle count, high-water float switch, cabin/engine/sea temperatures, barometer, wind speed, tank levels, RSSI, GPS coordinates, and arbitrary `extra` sensor fields. Partial frames merge cleanly without overwriting unrelated sensors.
- **Haversine GPS Anchor Watch**: Drop an anchor pin at the vessel's current GPS fix (or custom coordinates) with a configurable swing radius in meters; BoatMon computes live swing distance and triggers critical `anchor_drag` alerts if the boat drifts outside the circle.
- **Automated Watchdog & Hysteresis Alerts**: Background sweep detects stale/offline vessels, low/critical battery voltage, AC shore power loss, excessive hourly bilge cycling, high temperatures, and high-water alarms — with live SSE push and optional JSON webhook delivery (`ALERT_WEBHOOK_URL`).
- **Minimal Non-Root Container**: Multi-stage `golang:alpine` → `alpine:latest` build (`CGO_ENABLED=0`), running as UID `10001` with built-in container `HEALTHCHECK` and persistent SQLite volume.

---

## Quick Start

### 1. Docker Compose

```bash
docker compose up -d --build
# Open http://localhost:8082 in a browser
```

### 2. Podman

```bash
podman build -t boatmon .
podman run -d --name boatmon --restart unless-stopped -p 8082:80 -v boatmon_data:/app/data boatmon
```

### 3. Local Go Binary

```bash
go mod tidy
PORT=8082 go run .
```

---

## Sending Telemetry & Heartbeats

### Legacy 2016 Heartbeat Ping
```bash
curl -fsS http://localhost:8082/
# -> logging time
```

### Microcontroller / Router Query-String Ping (ESP8266 / ESP32 / Teltonika)
```bash
curl -fsS "http://localhost:8082/heartbeat?vessel=sv-wanderer&v=12.84&start_v=12.95&amps=3.1&shore=1&bilge=0&temp=21.4&lat=41.4882&lon=-71.3215"
```

### Full JSON Telemetry (`POST /api/telemetry`)
```bash
curl -fsS -X POST http://localhost:8082/api/telemetry \
  -H "Content-Type: application/json" \
  -H "X-Ingest-Token: ${INGEST_TOKEN}" \
  -d '{
    "vessel_id": "sv-wanderer",
    "vessel_name": "S/V Wanderer",
    "house_battery_v": 12.78,
    "starter_battery_v": 12.92,
    "battery_current_a": 2.4,
    "shore_power": true,
    "bilge_active": false,
    "bilge_cycles": 0,
    "cabin_temp_c": 20.8,
    "engine_temp_c": 27.5,
    "water_temp_c": 16.2,
    "barometer_hpa": 1016.4,
    "wind_speed_kts": 9.5,
    "lat": 41.4882,
    "lon": -71.3215,
    "sog_kts": 0.1,
    "heading_deg": 188,
    "rssi_dbm": -61,
    "source": "esp32-nmea-bridge",
    "extra": { "solar_watts": 54 }
  }'
```

---

## HTTP API Reference

| Method & Path | Auth | Purpose |
|---|---|---|
| `GET /healthz`, `GET /api/health` | Public | Container liveness & SQLite readiness probe |
| `GET /` | UI / Ingest | Dashboard (`Accept: text/html`) or legacy `"logging time"` ping |
| `GET/POST /heartbeat`, `GET/POST /ping` | Ingest | Lightweight query/form/JSON heartbeat & sensor ping |
| `POST /api/telemetry`, `POST /api/heartbeat` | Ingest | Structured telemetry ingestion returning `IngestResult` JSON |
| `POST /api/logs` | Ingest | Append plain-text or structured JSON shipboard log entry |
| `GET /api/summary` | UI | Fleet summary, live vessel states, counts, and active alerts |
| `GET /api/vessels`, `GET /api/vessels/{id}` | UI | List or inspect vessels |
| `DELETE /api/vessels/{id}` | UI | Delete vessel and its telemetry/logs/alerts |
| `GET/PUT /api/vessels/{id}/thresholds` | UI | Inspect or update watchdog, battery, bilge & anchor rules |
| `GET /api/telemetry`, `GET /api/telemetry/export.csv` | UI | Query or export historical time-series telemetry |
| `GET /api/logs`, `GET /api/logs/export.csv` | UI | Filter/search logs or export CSV |
| `POST /api/import/legacy` | UI | Import 2016 `logfile` lines into SQLite |
| `GET /api/alerts`, `POST /api/alerts/{id}/{ack\|resolve}` | UI | List, acknowledge, or resolve alerts |
| `POST /api/simulate` | UI | Seed realistic telemetry or test alert scenarios |
| `GET /api/stream` | UI | Live SSE event stream (`snapshot`, `ingest`, `log`, `alert`) |

---

## Configuration (`.env`)

See [`.env.example`](.env.example) for all supported environment variables, including `INGEST_TOKEN` device authentication, `API_TOKEN` console protection, `ALERT_WEBHOOK_URL` notifications, and `STALE_SECONDS` watchdog intervals.
