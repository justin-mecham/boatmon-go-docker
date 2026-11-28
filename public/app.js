(() => {
  const state = {
    summary: null,
    selectedVesselId: "",
    telemetry: [],
    logs: [],
    chartMetric: "battery",
    chartHours: 2,
    eventSource: null,
    reconnectTimer: null,
  };

  const el = (id) => document.getElementById(id);

  function showToast(msg) {
    const t = el("toast");
    t.textContent = msg;
    t.hidden = false;
    clearTimeout(showToast._timer);
    showToast._timer = setTimeout(() => {
      t.hidden = true;
    }, 3200);
  }

  async function apiJSON(path, opts = {}) {
    const res = await fetch(path, {
      credentials: "same-origin",
      headers: {
        Accept: "application/json",
        ...(opts.body && typeof opts.body === "string" && !opts.headers?.["Content-Type"]
          ? { "Content-Type": "application/json" }
          : {}),
        ...(opts.headers || {}),
      },
      ...opts,
    });
    if (!res.ok) {
      let detail = res.statusText;
      try {
        const errObj = await res.json();
        if (errObj.error) detail = errObj.error;
      } catch (_) {}
      throw new Error(detail || `HTTP ${res.status}`);
    }
    return res.json();
  }

  function currentVessel() {
    if (!state.summary || !Array.isArray(state.summary.vessels) || state.summary.vessels.length === 0) {
      return null;
    }
    let found = state.summary.vessels.find((v) => v.id === state.selectedVesselId);
    if (!found) {
      found = state.summary.vessels[0];
      state.selectedVesselId = found.id;
    }
    return found;
  }

  function formatRelativeSec(sec) {
    if (sec == null || sec < 0) return ["—", ""];
    if (sec < 60) return [`${sec}s`, "ago"];
    if (sec < 3600) return [`${Math.floor(sec / 60)}m ${sec % 60}s`, "ago"];
    if (sec < 86400) return [`${Math.floor(sec / 3600)}h ${Math.floor((sec % 3600) / 60)}m`, "ago"];
    return [`${Math.floor(sec / 86400)}d`, "ago"];
  }

  function formatISOTime(iso) {
    if (!iso) return "—";
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) return iso;
    return d.toLocaleString(undefined, {
      month: "short",
      day: "2-digit",
      hour: "2-digit",
      minute: "2-digit",
      second: "2-digit",
      hour12: false,
    });
  }

  function renderSummary() {
    const sum = state.summary;
    if (!sum) return;

    el("appVersion").textContent = `v${sum.version || "2.0.0"}`;
    el("statVessels").textContent = `${sum.online_vessels} / ${sum.total_vessels}`;
    el("statAlerts").textContent = String(sum.open_alerts);
    el("statAlerts").style.color =
      sum.critical_alerts > 0 ? "var(--status-crit)" : sum.open_alerts > 0 ? "var(--status-warn)" : "";
    el("statHeartbeats").textContent = Number(sum.total_heartbeats || 0).toLocaleString();
    el("statTelemetry").textContent = Number(sum.total_telemetry || 0).toLocaleString();

    renderVesselTabs(sum.vessels || []);
    renderAlerts(sum.active_alerts || []);

    const v = currentVessel();
    if (!v) {
      el("emptyState").hidden = false;
      el("instrumentsGrid").hidden = true;
      el("chartSection").hidden = true;
      el("quickstartCurl").textContent = `curl -fsS "${window.location.origin}${window.location.pathname.replace(/\/$/, "")}/heartbeat?vessel=sv-wanderer&v=12.84&shore=1&temp=21.5"`;
      return;
    }

    el("emptyState").hidden = true;
    el("instrumentsGrid").hidden = false;
    el("chartSection").hidden = false;

    renderVesselInstruments(v);
    updateExportLinks(v.id);
  }

  function renderVesselTabs(vessels) {
    const nav = el("vesselTabs");
    nav.replaceChildren();
    if (vessels.length <= 1) return;

    vessels.forEach((v) => {
      const btn = document.createElement("button");
      btn.type = "button";
      btn.className = `vessel-tab${v.id === state.selectedVesselId ? " active" : ""}`;
      const dot = document.createElement("span");
      dot.className = `status-dot ${v.status || "nominal"}`;
      const label = document.createElement("span");
      label.textContent = `${v.name} (${v.id})`;
      btn.append(dot, label);
      btn.addEventListener("click", () => {
        state.selectedVesselId = v.id;
        renderSummary();
        refreshTelemetry();
        refreshLogs();
      });
      nav.appendChild(btn);
    });
  }

  function renderAlerts(alerts) {
    const stack = el("alertsStack");
    stack.replaceChildren();
    alerts.forEach((a) => {
      const card = document.createElement("div");
      card.className = `alert-banner ${a.severity === "warning" ? "warning" : "critical"}`;

      const meta = document.createElement("div");
      meta.className = "alert-meta";
      const title = document.createElement("div");
      title.className = "alert-title";
      const badge = document.createElement("span");
      badge.className = `badge ${a.severity}`;
      badge.textContent = a.status === "acknowledged" ? `${a.severity} · ACKED` : a.severity;
      const titleText = document.createElement("span");
      titleText.textContent = a.title;
      title.append(badge, titleText);

      const detail = document.createElement("div");
      detail.className = "alert-detail";
      detail.textContent = `${a.detail} · Triggered ${formatISOTime(a.triggered_at)}`;
      meta.append(title, detail);

      const actions = document.createElement("div");
      actions.style.display = "flex";
      actions.style.gap = "0.45rem";

      if (a.status === "open") {
        const ackBtn = document.createElement("button");
        ackBtn.type = "button";
        ackBtn.className = "btn btn-sm";
        ackBtn.textContent = "Acknowledge";
        ackBtn.addEventListener("click", () => actOnAlert(a.id, "ack"));
        actions.appendChild(ackBtn);
      }
      const resBtn = document.createElement("button");
      resBtn.type = "button";
      resBtn.className = "btn btn-sm";
      resBtn.textContent = "Resolve";
      resBtn.addEventListener("click", () => actOnAlert(a.id, "resolve"));
      actions.appendChild(resBtn);

      card.append(meta, actions);
      stack.appendChild(card);
    });
  }

  async function actOnAlert(id, action) {
    try {
      await apiJSON(`api/alerts/${id}/${action}`, { method: "POST" });
      await refreshSummary();
    } catch (err) {
      showToast(`Alert update failed: ${err.message}`);
    }
  }

  function renderVesselInstruments(v) {
    // 1. Heartbeat & Link
    const badge = el("vesselBadge");
    badge.className = `badge ${v.status}`;
    badge.textContent = v.status.toUpperCase();

    const [relVal, relUnit] = formatRelativeSec(v.seconds_since_seen);
    el("lastSeenVal").textContent = relVal;
    el("lastSeenUnit").textContent = relUnit;
    el("hbCountVal").textContent = Number(v.heartbeat_count || 0).toLocaleString();
    el("staleLimitVal").textContent = `${v.thresholds?.stale_seconds || 60}s`;
    el("sourceVal").textContent = v.last_source || "—";
    const rssiPart = v.rssi_dbm != null ? `${v.rssi_dbm} dBm` : "";
    const ipPart = v.last_remote_addr || "";
    el("rssiIpVal").textContent = [rssiPart, ipPart].filter(Boolean).join(" · ") || "—";

    // 2. Electrical
    const shoreBadge = el("shoreBadge");
    if (v.shore_power == null) {
      shoreBadge.className = "badge offline";
      shoreBadge.textContent = "AC UNKNOWN";
    } else if (v.shore_power) {
      shoreBadge.className = "badge nominal";
      shoreBadge.textContent = "SHORE AC ON";
    } else {
      shoreBadge.className = "badge warning";
      shoreBadge.textContent = "ON BATTERY";
    }

    const hv = v.house_battery_v;
    el("houseBattVal").textContent = hv != null ? hv.toFixed(2) : "—";
    const bar = el("houseBattBar");
    if (hv != null) {
      const pct = Math.max(0, Math.min(100, ((hv - 11.2) / (14.2 - 11.2)) * 100));
      bar.style.width = `${pct}%`;
      bar.className =
        hv <= (v.thresholds?.low_battery_crit_v ?? 11.7)
          ? "meter-fill crit"
          : hv <= (v.thresholds?.low_battery_warn_v ?? 12.1)
          ? "meter-fill warn"
          : "meter-fill";
    } else {
      bar.style.width = "0%";
    }
    el("startBattVal").textContent = v.starter_battery_v != null ? `${v.starter_battery_v.toFixed(2)}V` : "—";
    if (v.battery_current_a != null) {
      const sign = v.battery_current_a > 0 ? "+" : "";
      el("battCurrentVal").textContent = `${sign}${v.battery_current_a.toFixed(1)}A`;
    } else {
      el("battCurrentVal").textContent = "—";
    }
    el("battThresholdsVal").textContent = `${(v.thresholds?.low_battery_warn_v ?? 12.1).toFixed(1)}V / ${(v.thresholds?.low_battery_crit_v ?? 11.7).toFixed(1)}V`;
    const fuel = v.fuel_tank_pct != null ? `F ${Math.round(v.fuel_tank_pct)}%` : "";
    const water = v.water_tank_pct != null ? `W ${Math.round(v.water_tank_pct)}%` : "";
    el("tanksVal").textContent = [fuel, water].filter(Boolean).join(" · ") || "—";

    // 3. Bilge
    const bilgeBadge = el("bilgeBadge");
    if (v.high_water_alarm) {
      bilgeBadge.className = "badge critical";
      bilgeBadge.textContent = "HIGH WATER";
    } else if (v.bilge_active) {
      bilgeBadge.className = "badge warning";
      bilgeBadge.textContent = "PUMPING";
    } else {
      bilgeBadge.className = "badge nominal";
      bilgeBadge.textContent = "IDLE";
    }
    const cycHr = v.bilge_cycles_last_hr || 0;
    const maxHr = v.thresholds?.max_bilge_cycles_hr || 6;
    el("bilgeHrVal").textContent = String(cycHr);
    const bilgeBar = el("bilgeBar");
    bilgeBar.style.width = `${Math.min(100, (cycHr / maxHr) * 100)}%`;
    bilgeBar.className = cycHr >= maxHr ? "meter-fill crit" : cycHr >= maxHr * 0.65 ? "meter-fill warn" : "meter-fill";
    el("highWaterVal").textContent = v.high_water_alarm ? "ALARM!" : "DRY";
    el("highWaterVal").style.color = v.high_water_alarm ? "var(--status-crit)" : "";
    el("bilgeTotalVal").textContent = String(v.bilge_cycles_total || 0);
    el("bilgeLimitVal").textContent = `${maxHr} / hr`;
    el("bilgeStateText").textContent = v.bilge_active ? "Pump Running" : "Standby";

    // 4. Anchor Watch & GPS
    const anchorBadge = el("anchorBadge");
    const rad = v.thresholds?.anchor_radius_m || 45;
    el("anchorRadVal").textContent = `${Math.round(rad)}m`;
    if (v.thresholds?.anchor_enabled) {
      const dist = v.anchor_distance_m;
      if (dist != null && dist > rad) {
        anchorBadge.className = "badge critical";
        anchorBadge.textContent = "DRAGGING";
      } else {
        anchorBadge.className = "badge nominal";
        anchorBadge.textContent = "HOLDING";
      }
      el("anchorDistVal").textContent = dist != null ? `${dist.toFixed(1)}m` : "—";
    } else {
      anchorBadge.className = "badge offline";
      anchorBadge.textContent = "OFF";
      el("anchorDistVal").textContent = "Disabled";
    }
    const sog = v.sog_kts != null ? `${v.sog_kts.toFixed(1)} kts` : "";
    const hdg = v.heading_deg != null ? `${Math.round(v.heading_deg)}°` : "";
    el("sogHdgVal").textContent = [sog, hdg].filter(Boolean).join(" / ") || "—";
    el("latLonVal").textContent =
      v.lat != null && v.lon != null ? `${v.lat.toFixed(4)}, ${v.lon.toFixed(4)}` : "No GPS fix";
    drawAnchorRadar(v);

    // 5. Environment
    el("cabinTempVal").textContent = v.cabin_temp_c != null ? v.cabin_temp_c.toFixed(1) : "—";
    el("engineTempVal").textContent = v.engine_temp_c != null ? `${v.engine_temp_c.toFixed(1)}°C` : "—";
    el("waterTempVal").textContent = v.water_temp_c != null ? `${v.water_temp_c.toFixed(1)}°C` : "—";
    const baro = v.barometer_hpa != null ? `${v.barometer_hpa.toFixed(1)} hPa` : "";
    const hum = v.humidity_pct != null ? `${Math.round(v.humidity_pct)}%` : "";
    el("baroHumVal").textContent = [baro, hum].filter(Boolean).join(" · ") || "—";
    el("windVal").textContent = v.wind_speed_kts != null ? `${v.wind_speed_kts.toFixed(1)} kts` : "—";

    // 6. Last message & custom extra fields
    el("lastMsgVal").textContent = `${v.last_message || "Heartbeat"} (${formatISOTime(v.last_seen_at)})`;
    const extraGrid = el("extraSensorsGrid");
    extraGrid.replaceChildren();
    if (v.extra) {
      Object.entries(v.extra).slice(0, 6).forEach(([k, val]) => {
        const item = document.createElement("div");
        item.className = "kv-item";
        const lbl = document.createElement("span");
        lbl.className = "kv-label";
        lbl.textContent = k;
        const vv = document.createElement("span");
        vv.className = "kv-val";
        vv.textContent = String(val);
        item.append(lbl, vv);
        extraGrid.appendChild(item);
      });
    }
  }

  function drawAnchorRadar(v) {
    const canvas = el("anchorCanvas");
    if (!canvas) return;
    const dpr = window.devicePixelRatio || 1;
    const size = 128;
    canvas.width = size * dpr;
    canvas.height = size * dpr;
    const ctx = canvas.getContext("2d");
    ctx.scale(dpr, dpr);
    ctx.clearRect(0, 0, size, size);

    const cx = size / 2;
    const cy = size / 2;
    const maxR = size / 2 - 12;

    // Crosshairs & range rings
    ctx.strokeStyle = "rgba(56, 189, 248, 0.18)";
    ctx.lineWidth = 1;
    ctx.beginPath();
    ctx.moveTo(cx, 6);
    ctx.lineTo(cx, size - 6);
    ctx.moveTo(6, cy);
    ctx.lineTo(size - 6, cy);
    ctx.stroke();

    ctx.setLineDash([3, 3]);
    ctx.beginPath();
    ctx.arc(cx, cy, maxR * 0.5, 0, Math.PI * 2);
    ctx.stroke();

    // Watch circle
    const dragging = v.thresholds?.anchor_enabled && v.anchor_distance_m != null && v.anchor_distance_m > (v.thresholds?.anchor_radius_m || 45);
    ctx.strokeStyle = dragging ? "rgba(239, 68, 68, 0.85)" : "rgba(45, 212, 191, 0.65)";
    ctx.lineWidth = 1.5;
    ctx.beginPath();
    ctx.arc(cx, cy, maxR * 0.78, 0, Math.PI * 2);
    ctx.stroke();
    ctx.setLineDash([]);

    // Center anchor dot
    ctx.fillStyle = "#38bdf8";
    ctx.beginPath();
    ctx.arc(cx, cy, 3, 0, Math.PI * 2);
    ctx.fill();

    const aLat = v.thresholds?.anchor_lat;
    const aLon = v.thresholds?.anchor_lon;
    const radM = v.thresholds?.anchor_radius_m || 45;
    const scaleMPerPx = (radM / (maxR * 0.78));

    if (aLat != null && aLon != null && v.lat != null && v.lon != null) {
      const cosLat = Math.cos((aLat * Math.PI) / 180);
      // Plot recent swing breadcrumb trail
      if (state.telemetry.length > 1) {
        ctx.strokeStyle = "rgba(56, 189, 248, 0.35)";
        ctx.lineWidth = 1.25;
        ctx.beginPath();
        let started = false;
        [...state.telemetry].reverse().forEach((p) => {
          if (p.lat == null || p.lon == null) return;
          const dxM = (p.lon - aLon) * 111320 * cosLat;
          const dyM = (p.lat - aLat) * 110540;
          const px = Math.max(8, Math.min(size - 8, cx + dxM / scaleMPerPx));
          const py = Math.max(8, Math.min(size - 8, cy - dyM / scaleMPerPx));
          if (!started) {
            ctx.moveTo(px, py);
            started = true;
          } else {
            ctx.lineTo(px, py);
          }
        });
        ctx.stroke();
      }

      const dxM = (v.lon - aLon) * 111320 * cosLat;
      const dyM = (v.lat - aLat) * 110540;
      const bx = Math.max(8, Math.min(size - 8, cx + dxM / scaleMPerPx));
      const by = Math.max(8, Math.min(size - 8, cy - dyM / scaleMPerPx));

      ctx.fillStyle = dragging ? "#ef4444" : "#10b981";
      ctx.beginPath();
      ctx.arc(bx, by, 5, 0, Math.PI * 2);
      ctx.fill();
    }
  }

  function drawTelemetryChart() {
    const canvas = el("telemetryChart");
    if (!canvas) return;
    const rect = canvas.parentElement.getBoundingClientRect();
    if (rect.width <= 0 || rect.height <= 0) return;

    const dpr = window.devicePixelRatio || 1;
    canvas.width = rect.width * dpr;
    canvas.height = rect.height * dpr;
    const ctx = canvas.getContext("2d");
    ctx.scale(dpr, dpr);

    const w = rect.width;
    const h = rect.height;
    ctx.clearRect(0, 0, w, h);

    const points = [...state.telemetry].reverse(); // chronological order
    let extractor = (p) => p.house_battery_v;
    let unit = "V";
    let stroke = "#38bdf8";
    let secondaryExtractor = null;
    let secondaryStroke = "#f59e0b";

    if (state.chartMetric === "temps") {
      extractor = (p) => p.cabin_temp_c;
      secondaryExtractor = (p) => p.engine_temp_c;
      unit = "°C";
      stroke = "#2dd4bf";
    } else if (state.chartMetric === "wind") {
      extractor = (p) => p.wind_speed_kts;
      unit = "kts";
      stroke = "#a78bfa";
    } else if (state.chartMetric === "anchor") {
      extractor = (p) => p.anchor_distance_m;
      unit = "m";
      stroke = "#34d399";
    }

    const series = points
      .map((p) => ({
        t: new Date(p.recorded_at).getTime(),
        v: extractor(p),
        v2: secondaryExtractor ? secondaryExtractor(p) : null,
      }))
      .filter((d) => !Number.isNaN(d.t) && (d.v != null || d.v2 != null));

    if (series.length === 0) {
      ctx.fillStyle = "#5e7a99";
      ctx.font = "13px sans-serif";
      ctx.textAlign = "center";
      ctx.fillText("No telemetry samples for selected metric yet.", w / 2, h / 2);
      return;
    }

    let vals = [];
    series.forEach((s) => {
      if (s.v != null) vals.push(s.v);
      if (s.v2 != null) vals.push(s.v2);
    });
    let minV = Math.min(...vals);
    let maxV = Math.max(...vals);
    if (maxV - minV < 0.4) {
      minV -= 0.5;
      maxV += 0.5;
    } else {
      const pad = (maxV - minV) * 0.12;
      minV -= pad;
      maxV += pad;
    }

    const padL = 52;
    const padR = 16;
    const padT = 14;
    const padB = 28;
    const plotW = w - padL - padR;
    const plotH = h - padT - padB;

    const minT = series[0].t;
    const maxT = series[series.length - 1].t === minT ? minT + 1000 : series[series.length - 1].t;

    // Horizontal gridlines & Y labels
    ctx.strokeStyle = "rgba(27, 49, 77, 0.7)";
    ctx.fillStyle = "#8fa9c7";
    ctx.font = "11px monospace";
    ctx.textAlign = "right";
    for (let i = 0; i <= 4; i++) {
      const y = padT + (plotH * i) / 4;
      const val = maxV - ((maxV - minV) * i) / 4;
      ctx.beginPath();
      ctx.moveTo(padL, y);
      ctx.lineTo(w - padR, y);
      ctx.stroke();
      ctx.fillText(`${val.toFixed(1)}${unit}`, padL - 6, y + 4);
    }

    // Time axis labels
    ctx.textAlign = "left";
    ctx.fillText(new Date(minT).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", hour12: false }), padL, h - 6);
    ctx.textAlign = "right";
    ctx.fillText(new Date(maxT).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", hour12: false }), w - padR, h - 6);

    const plotLine = (pick, color, fillUnder) => {
      const pts = series
        .filter((s) => pick(s) != null)
        .map((s) => ({
          x: padL + ((s.t - minT) / (maxT - minT)) * plotW,
          y: padT + (1 - (pick(s) - minV) / (maxV - minV)) * plotH,
        }));
      if (pts.length === 0) return;

      if (fillUnder && pts.length > 1) {
        const grad = ctx.createLinearGradient(0, padT, 0, padT + plotH);
        grad.addColorStop(0, "rgba(56, 189, 248, 0.25)");
        grad.addColorStop(1, "rgba(56, 189, 248, 0.0)");
        ctx.fillStyle = grad;
        ctx.beginPath();
        ctx.moveTo(pts[0].x, padT + plotH);
        pts.forEach((p) => ctx.lineTo(p.x, p.y));
        ctx.lineTo(pts[pts.length - 1].x, padT + plotH);
        ctx.closePath();
        ctx.fill();
      }

      ctx.strokeStyle = color;
      ctx.lineWidth = 2.2;
      ctx.beginPath();
      pts.forEach((p, idx) => (idx === 0 ? ctx.moveTo(p.x, p.y) : ctx.lineTo(p.x, p.y)));
      ctx.stroke();

      if (pts.length <= 40) {
        ctx.fillStyle = color;
        pts.forEach((p) => {
          ctx.beginPath();
          ctx.arc(p.x, p.y, 2.6, 0, Math.PI * 2);
          ctx.fill();
        });
      }
    };

    plotLine((s) => s.v, stroke, true);
    if (secondaryExtractor) {
      plotLine((s) => s.v2, secondaryStroke, false);
    }
  }

  function renderLogs() {
    const list = el("logList");
    list.replaceChildren();
    if (!state.logs || state.logs.length === 0) {
      const empty = document.createElement("div");
      empty.style.padding = "1.2rem";
      empty.style.color = "var(--text-muted)";
      empty.textContent = "No matching log entries.";
      list.appendChild(empty);
      return;
    }

    state.logs.forEach((entry) => {
      const row = document.createElement("div");
      row.className = "log-row";

      const ts = document.createElement("span");
      ts.className = "log-ts";
      ts.textContent = formatISOTime(entry.created_at);

      const lvl = document.createElement("span");
      lvl.className = `log-lvl ${entry.level || "info"}`;
      lvl.textContent = entry.level || "info";

      const src = document.createElement("span");
      src.className = "log-src";
      src.title = entry.source || "";
      src.textContent = entry.source || "http";

      const msg = document.createElement("span");
      msg.className = "log-msg";
      msg.textContent = entry.message;

      row.append(ts, lvl, src, msg);
      list.appendChild(row);
    });
  }

  function updateExportLinks(vesselId) {
    const q = vesselId ? `?vessel_id=${encodeURIComponent(vesselId)}` : "";
    el("exportTelemetryBtn").href = `api/telemetry/export.csv${q}`;
    el("exportLogsBtn").href = `api/logs/export.csv${q}`;
  }

  async function refreshSummary() {
    state.summary = await apiJSON("api/summary");
    renderSummary();
  }

  async function refreshTelemetry() {
    const v = currentVessel();
    if (!v) return;
    const data = await apiJSON(`api/telemetry?vessel_id=${encodeURIComponent(v.id)}&hours=${state.chartHours}&limit=360`);
    state.telemetry = data.telemetry || [];
    drawTelemetryChart();
    drawAnchorRadar(v);
  }

  async function refreshLogs() {
    const v = currentVessel();
    const params = new URLSearchParams({ limit: "150" });
    if (v) params.set("vessel_id", v.id);
    const lvl = el("logLevelSelect").value;
    if (lvl && lvl !== "all") params.set("level", lvl);
    const q = el("logSearchInput").value.trim();
    if (q) params.set("q", q);

    const data = await apiJSON(`api/logs?${params.toString()}`);
    state.logs = data.logs || [];
    renderLogs();
  }

  function setStreamBadge(connected) {
    const pill = el("streamStatus");
    const label = el("streamLabel");
    if (connected) {
      pill.classList.remove("disconnected");
      label.textContent = "LIVE STREAM";
    } else {
      pill.classList.add("disconnected");
      label.textContent = "RECONNECTING";
    }
  }

  function connectSSE() {
    if (state.eventSource) {
      state.eventSource.close();
      state.eventSource = null;
    }
    clearTimeout(state.reconnectTimer);

    const es = new EventSource("api/stream");
    state.eventSource = es;

    es.onopen = () => setStreamBadge(true);

    es.addEventListener("snapshot", (ev) => {
      try {
        state.summary = JSON.parse(ev.data);
        renderSummary();
      } catch (_) {}
    });

    es.addEventListener("ingest", () => {
      refreshSummary().catch(() => {});
      refreshTelemetry().catch(() => {});
      refreshLogs().catch(() => {});
    });

    es.addEventListener("log", () => {
      refreshLogs().catch(() => {});
    });

    es.addEventListener("alert", (ev) => {
      try {
        const a = JSON.parse(ev.data);
        showToast(`${a.status === "resolved" ? "Resolved" : "Alert"}: ${a.title}`);
      } catch (_) {}
      refreshSummary().catch(() => {});
    });

    es.onerror = () => {
      setStreamBadge(false);
      es.close();
      state.eventSource = null;
      state.reconnectTimer = setTimeout(connectSSE, 3500);
    };
  }

  async function runScenario(scenario) {
    const v = currentVessel();
    try {
      await apiJSON("api/simulate", {
        method: "POST",
        body: JSON.stringify({
          vessel_id: v ? v.id : "sv-wanderer",
          vessel_name: v ? v.name : "S/V Wanderer",
          scenario,
        }),
      });
      showToast(`Executed scenario: ${scenario}`);
      await Promise.all([refreshSummary(), refreshTelemetry(), refreshLogs()]);
    } catch (err) {
      showToast(`Simulation error: ${err.message}`);
    }
  }

  function populateThresholdsModal() {
    const v = currentVessel();
    const t = v?.thresholds || {
      stale_seconds: 60,
      low_battery_warn_v: 12.1,
      low_battery_crit_v: 11.7,
      high_cabin_temp_c: 40,
      high_engine_temp_c: 92,
      max_bilge_cycles_hr: 6,
      alert_shore_power_loss: true,
      anchor_enabled: false,
      anchor_lat: null,
      anchor_lon: null,
      anchor_radius_m: 45,
    };
    el("thrStaleSec").value = t.stale_seconds;
    el("thrBilgeMax").value = t.max_bilge_cycles_hr;
    el("thrBattWarn").value = t.low_battery_warn_v;
    el("thrBattCrit").value = t.low_battery_crit_v;
    el("thrCabinTemp").value = t.high_cabin_temp_c;
    el("thrEngineTemp").value = t.high_engine_temp_c;
    el("thrShoreLoss").checked = Boolean(t.alert_shore_power_loss);
    el("thrAnchorEnabled").checked = Boolean(t.anchor_enabled);
    el("thrAnchorLat").value = t.anchor_lat != null ? t.anchor_lat : "";
    el("thrAnchorLon").value = t.anchor_lon != null ? t.anchor_lon : "";
    el("thrAnchorRadius").value = t.anchor_radius_m || 45;
  }

  function wireUI() {
    // Tick relative "last seen" counter smoothly every second
    setInterval(() => {
      if (!state.summary || !state.summary.vessels) return;
      state.summary.vessels.forEach((v) => {
        if (typeof v.seconds_since_seen === "number") {
          v.seconds_since_seen += 1;
          v.online = v.seconds_since_seen <= (v.thresholds?.stale_seconds || 60);
        }
      });
      const v = currentVessel();
      if (v) {
        const [rv, ru] = formatRelativeSec(v.seconds_since_seen);
        el("lastSeenVal").textContent = rv;
        el("lastSeenUnit").textContent = ru;
      }
    }, 1000);

    // Reconnect SSE & refresh on tab resume (critical for iOS WKWebView / mobile tabs)
    document.addEventListener("visibilitychange", () => {
      if (document.visibilityState === "visible") {
        connectSSE();
        refreshSummary().catch(() => {});
        refreshTelemetry().catch(() => {});
        refreshLogs().catch(() => {});
      }
    });

    window.addEventListener("resize", () => drawTelemetryChart());

    // Modals open/close
    el("openSimBtn").addEventListener("click", () => {
      const v = currentVessel();
      if (v) {
        el("custVesselId").value = v.id;
        el("custVesselName").value = v.name;
      }
      el("simModal").hidden = false;
    });

    el("openThresholdsBtn").addEventListener("click", () => {
      if (!currentVessel()) {
        showToast("Seed or send a heartbeat first to configure vessel thresholds.");
        return;
      }
      populateThresholdsModal();
      el("thresholdsModal").hidden = false;
    });

    el("openImportModalBtn").addEventListener("click", () => {
      el("importModal").hidden = false;
    });

    document.querySelectorAll("[data-close]").forEach((btn) => {
      btn.addEventListener("click", () => {
        el(btn.dataset.close).hidden = true;
      });
    });

    // Empty state & simulator buttons
    el("seedDemoBtn").addEventListener("click", () => runScenario("cruise_history"));
    el("quickPingBtn").addEventListener("click", () => runScenario("nominal"));

    document.querySelectorAll("[data-sim]").forEach((btn) => {
      btn.addEventListener("click", () => {
        el("simModal").hidden = true;
        runScenario(btn.dataset.sim);
      });
    });

    el("legacyPingTestBtn").addEventListener("click", async () => {
      try {
        const res = await fetch("heartbeat", { headers: { Accept: "text/plain" } });
        const txt = await res.text();
        el("simModal").hidden = true;
        showToast(`GET /heartbeat -> "${txt}"`);
        await Promise.all([refreshSummary(), refreshLogs()]);
      } catch (err) {
        showToast(`Ping failed: ${err.message}`);
      }
    });

    el("customTelemetryForm").addEventListener("submit", async (ev) => {
      ev.preventDefault();
      try {
        await apiJSON("api/telemetry", {
          method: "POST",
          body: JSON.stringify({
            vessel_id: el("custVesselId").value.trim(),
            vessel_name: el("custVesselName").value.trim(),
            house_battery_v: parseFloat(el("custVolts").value),
            cabin_temp_c: parseFloat(el("custTemp").value),
            shore_power: true,
            source: "manual-console",
          }),
        });
        el("simModal").hidden = true;
        showToast("Telemetry frame recorded");
        await Promise.all([refreshSummary(), refreshTelemetry(), refreshLogs()]);
      } catch (err) {
        showToast(`Error: ${err.message}`);
      }
    });

    // Thresholds save & anchor drop
    el("dropAnchorHereBtn").addEventListener("click", () => {
      const v = currentVessel();
      if (!v || v.lat == null || v.lon == null) {
        showToast("Current vessel has no GPS fix yet.");
        return;
      }
      el("thrAnchorLat").value = v.lat.toFixed(6);
      el("thrAnchorLon").value = v.lon.toFixed(6);
      el("thrAnchorEnabled").checked = true;
      showToast("Anchor coordinates set to current vessel GPS");
    });

    el("thresholdsForm").addEventListener("submit", async (ev) => {
      ev.preventDefault();
      const v = currentVessel();
      if (!v) return;
      const latRaw = el("thrAnchorLat").value.trim();
      const lonRaw = el("thrAnchorLon").value.trim();
      const payload = {
        stale_seconds: parseInt(el("thrStaleSec").value, 10),
        max_bilge_cycles_hr: parseInt(el("thrBilgeMax").value, 10),
        low_battery_warn_v: parseFloat(el("thrBattWarn").value),
        low_battery_crit_v: parseFloat(el("thrBattCrit").value),
        high_cabin_temp_c: parseFloat(el("thrCabinTemp").value),
        high_engine_temp_c: parseFloat(el("thrEngineTemp").value),
        alert_shore_power_loss: el("thrShoreLoss").checked,
        anchor_enabled: el("thrAnchorEnabled").checked,
        anchor_lat: latRaw !== "" ? parseFloat(latRaw) : null,
        anchor_lon: lonRaw !== "" ? parseFloat(lonRaw) : null,
        anchor_radius_m: parseFloat(el("thrAnchorRadius").value) || 45,
      };
      try {
        await apiJSON(`api/vessels/${encodeURIComponent(v.id)}/thresholds`, {
          method: "PUT",
          body: JSON.stringify(payload),
        });
        el("thresholdsModal").hidden = true;
        showToast("Watchdog & anchor rules saved");
        await refreshSummary();
      } catch (err) {
        showToast(`Save failed: ${err.message}`);
      }
    });

    // Delete vessel
    el("deleteVesselBtn").addEventListener("click", async () => {
      const v = currentVessel();
      if (!v) return;
      if (!window.confirm(`Delete vessel "${v.name}" and all its telemetry/logs?`)) return;
      try {
        await apiJSON(`api/vessels/${encodeURIComponent(v.id)}`, { method: "DELETE" });
        state.selectedVesselId = "";
        showToast(`Deleted ${v.name}`);
        await Promise.all([refreshSummary(), refreshLogs()]);
      } catch (err) {
        showToast(`Delete failed: ${err.message}`);
      }
    });

    // Chart tabs
    el("metricTabs").addEventListener("click", (ev) => {
      const btn = ev.target.closest("[data-metric]");
      if (!btn) return;
      el("metricTabs").querySelectorAll(".seg-btn").forEach((b) => b.classList.remove("active"));
      btn.classList.add("active");
      state.chartMetric = btn.dataset.metric;
      drawTelemetryChart();
    });

    el("rangeTabs").addEventListener("click", (ev) => {
      const btn = ev.target.closest("[data-hours]");
      if (!btn) return;
      el("rangeTabs").querySelectorAll(".seg-btn").forEach((b) => b.classList.remove("active"));
      btn.classList.add("active");
      state.chartHours = parseInt(btn.dataset.hours, 10);
      refreshTelemetry().catch(() => {});
    });

    // Log filters & compose
    let searchDebounce = null;
    el("logSearchInput").addEventListener("input", () => {
      clearTimeout(searchDebounce);
      searchDebounce = setTimeout(() => refreshLogs().catch(() => {}), 220);
    });
    el("logLevelSelect").addEventListener("change", () => refreshLogs().catch(() => {}));

    el("logComposeForm").addEventListener("submit", async (ev) => {
      ev.preventDefault();
      const msg = el("composeMessage").value.trim();
      if (!msg) return;
      const v = currentVessel();
      try {
        await apiJSON("api/logs", {
          method: "POST",
          body: JSON.stringify({
            vessel_id: v ? v.id : undefined,
            level: el("composeLevel").value,
            source: "ship-log",
            message: msg,
          }),
        });
        el("composeMessage").value = "";
        await refreshLogs();
      } catch (err) {
        showToast(`Log post failed: ${err.message}`);
      }
    });

    // Legacy 2016 logfile import
    el("runLegacyImportBtn").addEventListener("click", async () => {
      const text = el("legacyImportText").value.trim();
      if (!text) return;
      const v = currentVessel();
      const q = v ? `?vessel_id=${encodeURIComponent(v.id)}` : "";
      try {
        const res = await fetch(`api/import/legacy${q}`, {
          method: "POST",
          headers: { "Content-Type": "text/plain" },
          body: text,
        });
        const data = await res.json();
        if (!res.ok) throw new Error(data.error || "Import failed");
        el("importModal").hidden = true;
        el("legacyImportText").value = "";
        showToast(`Imported ${data.imported} legacy log lines`);
        await Promise.all([refreshSummary(), refreshLogs()]);
      } catch (err) {
        showToast(`Import failed: ${err.message}`);
      }
    });
  }

  async function init() {
    wireUI();
    try {
      await refreshSummary();
      await Promise.all([refreshTelemetry(), refreshLogs()]);
    } catch (err) {
      showToast(`Initial load error: ${err.message}`);
    }
    connectSSE();
  }

  init();
})();
