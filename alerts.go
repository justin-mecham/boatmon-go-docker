package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"
)

// EvaluateVesselAlerts inspects the live vessel state against its ThresholdRule,
// opening/updating active alerts or auto-resolving cleared ones without duplicate spam.
func (s *Store) EvaluateVesselAlerts(ctx context.Context, v VesselState, now time.Time) ([]Alert, error) {
	var changed []Alert
	rules := v.Thresholds

	// 1. Offline / Stale Heartbeat
	if !v.Online {
		val := float64(v.SecondsSinceSeen)
		thr := float64(rules.StaleSeconds)
		a, isNew, err := s.ensureAlert(ctx, v.ID, "vessel_offline", "critical",
			fmt.Sprintf("%s heartbeat stale", v.Name),
			fmt.Sprintf("No telemetry or ping for %ds (threshold %ds)", v.SecondsSinceSeen, rules.StaleSeconds),
			&val, &thr, now,
		)
		if err != nil {
			return nil, err
		}
		if isNew {
			changed = append(changed, a)
		}
	} else {
		if resolved, err := s.resolveAlertByKind(ctx, v.ID, "vessel_offline", now); err == nil && resolved != nil {
			changed = append(changed, *resolved)
		}
	}

	// 2. High Water Emergency Float Switch
	if v.HighWaterAlarm != nil && *v.HighWaterAlarm {
		val := 1.0
		thr := 0.0
		a, isNew, err := s.ensureAlert(ctx, v.ID, "high_water", "critical",
			fmt.Sprintf("HIGH WATER ALARM on %s", v.Name),
			"Bilge high-water float switch is triggered — check hull/thru-hulls immediately.",
			&val, &thr, now,
		)
		if err == nil && isNew {
			changed = append(changed, a)
		}
	} else if v.HighWaterAlarm != nil && !*v.HighWaterAlarm {
		if resolved, err := s.resolveAlertByKind(ctx, v.ID, "high_water", now); err == nil && resolved != nil {
			changed = append(changed, *resolved)
		}
	}

	// 3. House Battery Voltage (Critical vs Warning)
	if v.HouseBatteryV != nil {
		bv := *v.HouseBatteryV
		switch {
		case bv <= rules.LowBatteryCritV:
			thr := rules.LowBatteryCritV
			a, isNew, err := s.ensureAlert(ctx, v.ID, "low_battery", "critical",
				fmt.Sprintf("Critical house battery (%.2fV)", bv),
				fmt.Sprintf("House bank at %.2fV is at or below critical cutoff %.2fV.", bv, rules.LowBatteryCritV),
				&bv, &thr, now,
			)
			if err == nil && isNew {
				changed = append(changed, a)
			}
		case bv <= rules.LowBatteryWarnV:
			thr := rules.LowBatteryWarnV
			a, isNew, err := s.ensureAlert(ctx, v.ID, "low_battery", "warning",
				fmt.Sprintf("Low house battery (%.2fV)", bv),
				fmt.Sprintf("House bank at %.2fV dropped below warning threshold %.2fV.", bv, rules.LowBatteryWarnV),
				&bv, &thr, now,
			)
			if err == nil && isNew {
				changed = append(changed, a)
			}
		case bv >= rules.LowBatteryWarnV+0.15:
			// Hysteresis (+0.15V) avoids rapid alert flapping around threshold.
			if resolved, err := s.resolveAlertByKind(ctx, v.ID, "low_battery", now); err == nil && resolved != nil {
				changed = append(changed, *resolved)
			}
		}
	}

	// 4. Shore Power Loss
	if rules.AlertShorePowerLoss && v.ShorePower != nil {
		if !*v.ShorePower {
			val := 0.0
			thr := 1.0
			a, isNew, err := s.ensureAlert(ctx, v.ID, "shore_power_loss", "warning",
				fmt.Sprintf("Shore power disconnected on %s", v.Name),
				"AC shore power reports disconnected.",
				&val, &thr, now,
			)
			if err == nil && isNew {
				changed = append(changed, a)
			}
		} else {
			if resolved, err := s.resolveAlertByKind(ctx, v.ID, "shore_power_loss", now); err == nil && resolved != nil {
				changed = append(changed, *resolved)
			}
		}
	}

	// 5. Excessive Bilge Cycles per Hour
	if rules.MaxBilgeCyclesHr > 0 {
		if v.BilgeCyclesLastHr >= rules.MaxBilgeCyclesHr {
			val := float64(v.BilgeCyclesLastHr)
			thr := float64(rules.MaxBilgeCyclesHr)
			a, isNew, err := s.ensureAlert(ctx, v.ID, "bilge_excessive", "critical",
				fmt.Sprintf("Excessive bilge activity (%d/hr)", v.BilgeCyclesLastHr),
				fmt.Sprintf("Bilge cycled %d times in the past hour (max %d/hr).", v.BilgeCyclesLastHr, rules.MaxBilgeCyclesHr),
				&val, &thr, now,
			)
			if err == nil && isNew {
				changed = append(changed, a)
			}
		} else {
			if resolved, err := s.resolveAlertByKind(ctx, v.ID, "bilge_excessive", now); err == nil && resolved != nil {
				changed = append(changed, *resolved)
			}
		}
	}

	// 6. Cabin & Engine Temperatures
	if v.CabinTempC != nil && rules.HighCabinTempC > 0 {
		ct := *v.CabinTempC
		if ct >= rules.HighCabinTempC {
			thr := rules.HighCabinTempC
			a, isNew, err := s.ensureAlert(ctx, v.ID, "high_cabin_temp", "warning",
				fmt.Sprintf("High cabin temperature (%.1f°C)", ct),
				fmt.Sprintf("Cabin temperature %.1f°C exceeds limit %.1f°C.", ct, rules.HighCabinTempC),
				&ct, &thr, now,
			)
			if err == nil && isNew {
				changed = append(changed, a)
			}
		} else if ct <= rules.HighCabinTempC-1.5 {
			if resolved, err := s.resolveAlertByKind(ctx, v.ID, "high_cabin_temp", now); err == nil && resolved != nil {
				changed = append(changed, *resolved)
			}
		}
	}

	if v.EngineTempC != nil && rules.HighEngineTempC > 0 {
		et := *v.EngineTempC
		if et >= rules.HighEngineTempC {
			thr := rules.HighEngineTempC
			a, isNew, err := s.ensureAlert(ctx, v.ID, "high_engine_temp", "critical",
				fmt.Sprintf("Engine overheat alarm (%.1f°C)", et),
				fmt.Sprintf("Engine compartment/coolant %.1f°C exceeds %.1f°C.", et, rules.HighEngineTempC),
				&et, &thr, now,
			)
			if err == nil && isNew {
				changed = append(changed, a)
			}
		} else if et <= rules.HighEngineTempC-3.0 {
			if resolved, err := s.resolveAlertByKind(ctx, v.ID, "high_engine_temp", now); err == nil && resolved != nil {
				changed = append(changed, *resolved)
			}
		}
	}

	// 7. Anchor Drag Watch
	if rules.AnchorEnabled && v.AnchorDistanceM != nil && rules.AnchorRadiusM > 0 {
		dist := *v.AnchorDistanceM
		if dist > rules.AnchorRadiusM {
			thr := rules.AnchorRadiusM
			a, isNew, err := s.ensureAlert(ctx, v.ID, "anchor_drag", "critical",
				fmt.Sprintf("ANCHOR DRAG: %.0fm from drop", dist),
				fmt.Sprintf("%s swung %.1fm outside %.0fm anchor watch circle.", v.Name, dist-rules.AnchorRadiusM, rules.AnchorRadiusM),
				&dist, &thr, now,
			)
			if err == nil && isNew {
				changed = append(changed, a)
			}
		} else if dist <= rules.AnchorRadiusM*0.9 {
			if resolved, err := s.resolveAlertByKind(ctx, v.ID, "anchor_drag", now); err == nil && resolved != nil {
				changed = append(changed, *resolved)
			}
		}
	} else if !rules.AnchorEnabled {
		if resolved, err := s.resolveAlertByKind(ctx, v.ID, "anchor_drag", now); err == nil && resolved != nil {
			changed = append(changed, *resolved)
		}
	}

	return changed, nil
}

func (s *Store) ensureAlert(ctx context.Context, vesselID, kind, severity, title, detail string, val, thr *float64, now time.Time) (Alert, bool, error) {
	ts := now.UTC().Format(time.RFC3339)
	var existing Alert
	var vNull, tNull sql.NullFloat64

	err := s.db.QueryRowContext(ctx, `
		SELECT id, vessel_id, kind, severity, status, title, detail, value, threshold,
		       triggered_at, updated_at, acked_at, resolved_at
		FROM alerts
		WHERE vessel_id = ? AND kind = ? AND status IN ('open', 'acknowledged')
		ORDER BY id DESC LIMIT 1
	`, vesselID, kind).Scan(
		&existing.ID, &existing.VesselID, &existing.Kind, &existing.Severity, &existing.Status,
		&existing.Title, &existing.Detail, &vNull, &tNull,
		&existing.TriggeredAt, &existing.UpdatedAt, &existing.AckedAt, &existing.ResolvedAt,
	)
	if err == nil {
		escalated := existing.Severity == "warning" && severity == "critical"
		newStatus := existing.Status
		if escalated {
			newStatus = "open"
		}
		_, err = s.db.ExecContext(ctx, `
			UPDATE alerts
			SET severity = ?, status = ?, title = ?, detail = ?, value = ?, threshold = ?, updated_at = ?
			WHERE id = ?
		`, severity, newStatus, title, detail, floatPtrToNull(val), floatPtrToNull(thr), ts, existing.ID)
		existing.Severity = severity
		existing.Status = newStatus
		existing.Title = title
		existing.Detail = detail
		existing.Value = val
		existing.Threshold = thr
		existing.UpdatedAt = ts
		return existing, escalated, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Alert{}, false, err
	}

	res, err := s.db.ExecContext(ctx, `
		INSERT INTO alerts (vessel_id, kind, severity, status, title, detail, value, threshold, triggered_at, updated_at)
		VALUES (?, ?, ?, 'open', ?, ?, ?, ?, ?, ?)
	`, vesselID, kind, severity, title, detail, floatPtrToNull(val), floatPtrToNull(thr), ts, ts)
	if err != nil {
		return Alert{}, false, err
	}
	id, _ := res.LastInsertId()
	return Alert{
		ID:          id,
		VesselID:    vesselID,
		Kind:        kind,
		Severity:    severity,
		Status:      "open",
		Title:       title,
		Detail:      detail,
		Value:       val,
		Threshold:   thr,
		TriggeredAt: ts,
		UpdatedAt:   ts,
	}, true, nil
}

func (s *Store) resolveAlertByKind(ctx context.Context, vesselID, kind string, now time.Time) (*Alert, error) {
	ts := now.UTC().Format(time.RFC3339)
	var a Alert
	var vNull, tNull sql.NullFloat64
	err := s.db.QueryRowContext(ctx, `
		SELECT id, vessel_id, kind, severity, status, title, detail, value, threshold,
		       triggered_at, updated_at, acked_at, resolved_at
		FROM alerts
		WHERE vessel_id = ? AND kind = ? AND status IN ('open', 'acknowledged')
		ORDER BY id DESC LIMIT 1
	`, vesselID, kind).Scan(
		&a.ID, &a.VesselID, &a.Kind, &a.Severity, &a.Status,
		&a.Title, &a.Detail, &vNull, &tNull,
		&a.TriggeredAt, &a.UpdatedAt, &a.AckedAt, &a.ResolvedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	a.Value = nullToFloatPtr(vNull)
	a.Threshold = nullToFloatPtr(tNull)

	_, err = s.db.ExecContext(ctx, `
		UPDATE alerts SET status = 'resolved', resolved_at = ?, updated_at = ?
		WHERE vessel_id = ? AND kind = ? AND status IN ('open', 'acknowledged')
	`, ts, ts, vesselID, kind)
	if err != nil {
		return nil, err
	}
	a.Status = "resolved"
	a.ResolvedAt = ts
	a.UpdatedAt = ts
	return &a, nil
}

func (s *Store) ListAlerts(ctx context.Context, vesselID, status string, limit int) ([]Alert, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	query := `
		SELECT id, vessel_id, kind, severity, status, title, detail, value, threshold,
		       triggered_at, updated_at, acked_at, resolved_at
		FROM alerts WHERE 1=1`
	var args []any
	if vesselID != "" {
		query += ` AND vessel_id = ?`
		args = append(args, sanitizeVesselID(vesselID))
	}
	switch status {
	case "active":
		query += ` AND status IN ('open', 'acknowledged')`
	case "open", "acknowledged", "resolved":
		query += ` AND status = ?`
		args = append(args, status)
	}
	query += ` ORDER BY CASE WHEN status = 'open' THEN 0 WHEN status = 'acknowledged' THEN 1 ELSE 2 END, triggered_at DESC, id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Alert, 0)
	for rows.Next() {
		var a Alert
		var vNull, tNull sql.NullFloat64
		if err := rows.Scan(
			&a.ID, &a.VesselID, &a.Kind, &a.Severity, &a.Status,
			&a.Title, &a.Detail, &vNull, &tNull,
			&a.TriggeredAt, &a.UpdatedAt, &a.AckedAt, &a.ResolvedAt,
		); err != nil {
			return nil, err
		}
		a.Value = nullToFloatPtr(vNull)
		a.Threshold = nullToFloatPtr(tNull)
		out = append(out, a)
	}
	return out, nil
}

func (s *Store) UpdateAlertStatus(ctx context.Context, id int64, action string, now time.Time) (Alert, error) {
	ts := now.UTC().Format(time.RFC3339)
	switch action {
	case "ack", "acknowledge":
		_, err := s.db.ExecContext(ctx, `
			UPDATE alerts SET status = 'acknowledged', acked_at = ?, updated_at = ?
			WHERE id = ? AND status = 'open'
		`, ts, ts, id)
		if err != nil {
			return Alert{}, err
		}
	case "resolve":
		_, err := s.db.ExecContext(ctx, `
			UPDATE alerts SET status = 'resolved', resolved_at = ?, updated_at = ?
			WHERE id = ?
		`, ts, ts, id)
		if err != nil {
			return Alert{}, err
		}
	default:
		return Alert{}, fmt.Errorf("unsupported action %q", action)
	}

	var a Alert
	var vNull, tNull sql.NullFloat64
	err := s.db.QueryRowContext(ctx, `
		SELECT id, vessel_id, kind, severity, status, title, detail, value, threshold,
		       triggered_at, updated_at, acked_at, resolved_at
		FROM alerts WHERE id = ?
	`, id).Scan(
		&a.ID, &a.VesselID, &a.Kind, &a.Severity, &a.Status,
		&a.Title, &a.Detail, &vNull, &tNull,
		&a.TriggeredAt, &a.UpdatedAt, &a.AckedAt, &a.ResolvedAt,
	)
	a.Value = nullToFloatPtr(vNull)
	a.Threshold = nullToFloatPtr(tNull)
	return a, err
}

func dispatchAlertWebhook(webhookURL string, alert Alert) {
	if webhookURL == "" {
		return
	}
	go func() {
		payload := map[string]any{
			"event":     "boatmon.alert",
			"status":    alert.Status,
			"severity":  alert.Severity,
			"vessel_id": alert.VesselID,
			"kind":      alert.Kind,
			"title":     alert.Title,
			"detail":    alert.Detail,
			"timestamp": alert.UpdatedAt,
			"text":      fmt.Sprintf("[%s] %s — %s", alert.Severity, alert.Title, alert.Detail),
			"content":   fmt.Sprintf("**[%s] %s** — %s", alert.Severity, alert.Title, alert.Detail),
		}
		b, _ := json.Marshal(payload)
		client := &http.Client{Timeout: 6 * time.Second}
		req, err := http.NewRequest("POST", webhookURL, bytes.NewReader(b))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			log.Printf("alert webhook delivery error: %v", err)
			return
		}
		_ = resp.Body.Close()
	}()
}
