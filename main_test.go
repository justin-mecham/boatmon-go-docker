package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestServer(t *testing.T, customize func(*Config)) (*Server, *Store) {
	t.Helper()
	tmpDir := t.TempDir()
	pubDir := filepath.Join(tmpDir, "public")
	if err := os.MkdirAll(pubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pubDir, "index.html"), []byte("<!doctype html><title>BoatMon Console</title>"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := Config{
		Port:              "0",
		DataDir:           tmpDir,
		DBPath:            filepath.Join(tmpDir, "boatmon.db"),
		PublicDir:         pubDir,
		DefaultVesselID:   "sv-aurora",
		DefaultVesselName: "S/V Aurora",
		LegacyRootPing:    true,
		StaleSeconds:      60,
		RetentionDays:     90,
		MaxLogRows:        10000,
		Version:           "2.0.0-test",
		BuildDate:         "2026-11-28T00:00:00Z",
	}
	if customize != nil {
		customize(&cfg)
	}

	store, err := OpenStore(cfg.DBPath, cfg.StaleSeconds)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	srv := NewServer(cfg, store)
	return srv, store
}

func TestLegacyRootCompatibilityAndBrowserNegotiation(t *testing.T) {
	srv, _ := newTestServer(t, nil)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// 1. Headless 2016-style GET / -> "logging time" + increments heartbeat.
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/", nil)
	req.Header.Set("Accept", "*/*")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK || string(body) != "logging time" {
		t.Fatalf("expected 200 'logging time', got %d %q", resp.StatusCode, string(body))
	}

	// 2. Browser GET / with Accept: text/html -> serves HTML dashboard without adding bogus heartbeat.
	reqHTML, _ := http.NewRequest(http.MethodGet, ts.URL+"/", nil)
	reqHTML.Header.Set("Accept", "text/html,application/xhtml+xml")
	respHTML, err := http.DefaultClient.Do(reqHTML)
	if err != nil {
		t.Fatal(err)
	}
	htmlBytes, _ := io.ReadAll(respHTML.Body)
	respHTML.Body.Close()
	if !strings.Contains(string(htmlBytes), "BoatMon Console") {
		t.Fatalf("expected HTML dashboard, got %q", string(htmlBytes))
	}

	// Verify heartbeat count stayed 1 (HTML visit did not pollute heartbeats).
	sumResp, err := http.Get(ts.URL + "/api/summary")
	if err != nil {
		t.Fatal(err)
	}
	defer sumResp.Body.Close()
	var sum FleetSummary
	if err := json.NewDecoder(sumResp.Body).Decode(&sum); err != nil {
		t.Fatal(err)
	}
	if sum.TotalHeartbeats != 1 {
		t.Fatalf("expected 1 heartbeat, got %d", sum.TotalHeartbeats)
	}
}

func TestConcurrentHeartbeatsAndPartialSensorMerge(t *testing.T) {
	srv, _ := newTestServer(t, func(cfg *Config) {
		cfg.LegacyLogPath = filepath.Join(cfg.DataDir, "legacy.log")
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	const workers = 25
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			resp, err := http.Get(ts.URL + "/heartbeat?v=12.82&shore=1")
			if err != nil {
				t.Errorf("ping error: %v", err)
				return
			}
			_ = resp.Body.Close()
		}()
	}
	wg.Wait()

	// Send a partial bilge-only frame; house_battery_v should remain 12.82V!
	payload := `{"vessel_id":"sv-aurora","bilge_active":true,"bilge_cycles":1}`
	resp, err := http.Post(ts.URL+"/api/telemetry", "application/json", strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	var res IngestResult
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if res.Vessel.HeartbeatCount != workers+1 {
		t.Fatalf("expected %d heartbeats, got %d", workers+1, res.Vessel.HeartbeatCount)
	}
	if res.Vessel.HouseBatteryV == nil || *res.Vessel.HouseBatteryV != 12.82 {
		t.Fatalf("expected preserved house_battery_v=12.82, got %v", res.Vessel.HouseBatteryV)
	}
	if res.Vessel.BilgeActive == nil || !*res.Vessel.BilgeActive {
		t.Fatalf("expected bilge_active=true")
	}
}

func TestAlertsEscalationAnchorWatchAndStaleness(t *testing.T) {
	srv, _ := newTestServer(t, func(cfg *Config) {
		cfg.StaleSeconds = 30
	})
	clock := time.Date(2026, 11, 28, 18, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	srv.nowFn = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return clock
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		clock = clock.Add(d)
		clockMu.Unlock()
	}

	ts := httptest.NewServer(srv)
	defer ts.Close()

	// 1. Set anchor at 41.4900, -71.3100 with 40m radius.
	thrBody := `{"stale_seconds":30,"low_battery_warn_v":12.1,"low_battery_crit_v":11.7,"high_cabin_temp_c":40,"high_engine_temp_c":92,"max_bilge_cycles_hr":5,"alert_shore_power_loss":true,"anchor_enabled":true,"anchor_lat":41.4900,"anchor_lon":-71.3100,"anchor_radius_m":40}`
	req, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/vessels/sv-aurora/thresholds", strings.NewReader(thrBody))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("put thresholds failed: %v status=%d", err, resp.StatusCode)
	}
	resp.Body.Close()

	// 2. Send low battery warning + anchor drag (~75m south).
	tel := `{"vessel_id":"sv-aurora","house_battery_v":12.0,"shore_power":true,"lat":41.4893,"lon":-71.3100}`
	resp, err = http.Post(ts.URL+"/api/telemetry", "application/json", strings.NewReader(tel))
	if err != nil {
		t.Fatal(err)
	}
	var ir IngestResult
	_ = json.NewDecoder(resp.Body).Decode(&ir)
	resp.Body.Close()

	if ir.Vessel.AnchorDistanceM == nil || *ir.Vessel.AnchorDistanceM < 70 {
		t.Fatalf("expected anchor distance > 70m, got %v", ir.Vessel.AnchorDistanceM)
	}
	if ir.Vessel.OpenAlerts != 2 {
		t.Fatalf("expected 2 open alerts (low_battery + anchor_drag), got %d", ir.Vessel.OpenAlerts)
	}

	// 3. Escalate low_battery to critical (11.5V) and return inside anchor circle.
	advance(10 * time.Second)
	tel2 := `{"vessel_id":"sv-aurora","house_battery_v":11.5,"lat":41.4900,"lon":-71.3100}`
	resp, _ = http.Post(ts.URL+"/api/telemetry", "application/json", strings.NewReader(tel2))
	_ = json.NewDecoder(resp.Body).Decode(&ir)
	resp.Body.Close()
	if ir.Vessel.OpenAlerts != 1 || ir.Vessel.Status != "critical" {
		t.Fatalf("expected 1 critical low_battery alert after anchor return, got alerts=%d status=%s", ir.Vessel.OpenAlerts, ir.Vessel.Status)
	}

	// 4. Advance clock past stale_seconds (45s) and run watchdog sweep -> triggers vessel_offline.
	advance(45 * time.Second)
	srv.runWatchdogSweep(req.Context())

	alertsResp, _ := http.Get(ts.URL + "/api/alerts?vessel_id=sv-aurora&status=active")
	var alertsWrap struct {
		Alerts []Alert `json:"alerts"`
	}
	_ = json.NewDecoder(alertsResp.Body).Decode(&alertsWrap)
	alertsResp.Body.Close()
	if len(alertsWrap.Alerts) != 2 {
		t.Fatalf("expected 2 active alerts (low_battery + vessel_offline), got %d", len(alertsWrap.Alerts))
	}

	// 5. Recover battery (13.4V) and fresh heartbeat -> both alerts auto-resolve!
	advance(5 * time.Second)
	tel3 := `{"vessel_id":"sv-aurora","house_battery_v":13.4}`
	resp, _ = http.Post(ts.URL+"/api/telemetry", "application/json", strings.NewReader(tel3))
	_ = json.NewDecoder(resp.Body).Decode(&ir)
	resp.Body.Close()
	if ir.Vessel.OpenAlerts != 0 || ir.Vessel.Status != "nominal" {
		t.Fatalf("expected 0 open alerts and nominal status, got alerts=%d status=%s", ir.Vessel.OpenAlerts, ir.Vessel.Status)
	}
}

func TestLegacyImportAndCSVExports(t *testing.T) {
	srv, _ := newTestServer(t, nil)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	legacySample := "2016/08/23 04:54:23 Tue, 23 Aug 2016 04:54:23 UTC\n2016/08/23 04:54:29 Tue, 23 Aug 2016 04:54:29 UTC\n"
	resp, err := http.Post(ts.URL+"/api/import/legacy?vessel_id=sv-2016", "text/plain", strings.NewReader(legacySample))
	if err != nil {
		t.Fatal(err)
	}
	var imp map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&imp)
	resp.Body.Close()
	if int(imp["imported"].(float64)) != 2 {
		t.Fatalf("expected 2 imported rows, got %v", imp)
	}

	csvResp, err := http.Get(ts.URL + "/api/logs/export.csv?vessel_id=sv-2016")
	if err != nil {
		t.Fatal(err)
	}
	csvBytes, _ := io.ReadAll(csvResp.Body)
	csvResp.Body.Close()
	if !bytes.Contains(csvBytes, []byte("2016-08-23T04:54:23Z")) {
		t.Fatalf("expected parsed 2016 timestamp in CSV export, got %s", string(csvBytes))
	}
}

func TestIngestTokenAndAPITokenAuth(t *testing.T) {
	srv, _ := newTestServer(t, func(cfg *Config) {
		cfg.IngestToken = "boat-secret-123"
		cfg.APIToken = "console-secret-456"
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// 1. Unauthenticated ingest rejected with 401.
	resp, _ := http.Get(ts.URL + "/heartbeat")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without ingest token, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	// 2. Valid X-Ingest-Token succeeds.
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/heartbeat?v=12.7", nil)
	req.Header.Set("X-Ingest-Token", "boat-secret-123")
	resp, _ = http.DefaultClient.Do(req)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 with X-Ingest-Token, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	// 3. Unauthenticated API call and HTML dashboard both require API_TOKEN.
	apiResp, _ := http.Get(ts.URL + "/api/summary")
	if apiResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated /api/summary, got %d", apiResp.StatusCode)
	}
	apiResp.Body.Close()

	htmlReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/dashboard", nil)
	htmlReq.Header.Set("Accept", "text/html")
	htmlResp, _ := http.DefaultClient.Do(htmlReq)
	if htmlResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated browser, got %d", htmlResp.StatusCode)
	}
	htmlResp.Body.Close()

	// 4. Bearer API_TOKEN succeeds on management API and sets session cookie via ?api_token=.
	authedReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/summary", nil)
	authedReq.Header.Set("Authorization", "Bearer console-secret-456")
	authedResp, _ := http.DefaultClient.Do(authedReq)
	if authedResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 with valid Bearer API_TOKEN, got %d", authedResp.StatusCode)
	}
	authedResp.Body.Close()

	bootResp, _ := http.Get(ts.URL + "/dashboard?api_token=console-secret-456")
	if bootResp.StatusCode != http.StatusOK || len(bootResp.Cookies()) == 0 {
		t.Fatalf("expected 200 and session cookie from ?api_token bootstrap, got %d", bootResp.StatusCode)
	}
	sessionCookie := bootResp.Cookies()[0]
	bootResp.Body.Close()

	cookieReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/summary", nil)
	cookieReq.AddCookie(sessionCookie)
	cookieResp, _ := http.DefaultClient.Do(cookieReq)
	if cookieResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 with session cookie, got %d", cookieResp.StatusCode)
	}
	cookieResp.Body.Close()
}
