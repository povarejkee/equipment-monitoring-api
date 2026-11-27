package main

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// ── escalation of unacknowledged critical alerts ─────────────────────
//
// A Telegram message is sent once, when the alert is created; if nobody
// sees it the failure sits silently. A critical alert still unacknowledged
// after `after` is therefore sent again, then again every `repeat`, up to
// `max` re-sends in total. Acknowledging it in the web UI stops the chain.
//
// Rules that keep it from being noise: only critical alerts; not while the
// machine is stopped (someone has clearly handled it); not for alerts older
// than 24 h (a Telegram that was switched on late must not replay old
// history); and nothing at all unless Telegram is configured. A re-send is
// claimed with a single UPDATE ... RETURNING, so two server instances (or
// two overlapping runs) never both send it.

type escalationConfig struct {
	after  time.Duration // first re-send; 0 disables escalation
	repeat time.Duration // spacing of later re-sends
	max    int           // re-sends per alert
}

const (
	defaultEscalationAfter  = 15 * time.Minute
	defaultEscalationRepeat = 60 * time.Minute
	defaultEscalationMax    = 3
	escalationLookback      = 24 * time.Hour
	escalationCheckEvery    = 30 * time.Second
)

func defaultEscalationConfig() escalationConfig {
	return escalationConfig{after: defaultEscalationAfter, repeat: defaultEscalationRepeat, max: defaultEscalationMax}
}

// escalationFromEnv reads ALERT_ESCALATION_MINUTES: minutes before the first
// re-send (default 15; 0 turns escalation off). Anything unparseable or
// negative keeps the default rather than silently disabling a safety net.
func escalationFromEnv() escalationConfig {
	c := defaultEscalationConfig()
	if v := strings.TrimSpace(os.Getenv("ALERT_ESCALATION_MINUTES")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 && n <= 24*60 {
			c.after = time.Duration(n) * time.Minute
		} else {
			logger.Warn("ignoring invalid ALERT_ESCALATION_MINUTES", "value", v)
		}
	}
	return c
}

func (s *Store) SetEscalation(c escalationConfig) { s.escalation = c }

// EscalateAlerts re-sends every critical alert that is due and returns how
// many it sent.
func (s *Store) EscalateAlerts(ctx context.Context, now time.Time) (int, error) {
	c := s.escalation
	if c.after <= 0 || s.notifier == nil {
		return 0, nil
	}
	if e, ok := s.notifier.(interface{ Enabled() bool }); ok && !e.Enabled() {
		return 0, nil // nothing would be sent; don't use up the re-sends
	}

	rows, err := s.pool.Query(ctx, `
		WITH due AS (
			SELECT a.id FROM alerts a JOIN machines m ON m.id = a.machine_id
			WHERE a.severity = 'critical' AND NOT a.acknowledged
			  AND a.timestamp > $1::timestamptz - make_interval(secs => $5)
			  AND m.status NOT IN ('offline', 'maintenance')
			  AND a.escalation_count < $4
			  AND ( (a.escalation_count = 0 AND a.timestamp    <= $1::timestamptz - make_interval(secs => $2))
			     OR (a.escalation_count > 0 AND a.escalated_at <= $1::timestamptz - make_interval(secs => $3)) )
			FOR UPDATE OF a SKIP LOCKED
		)
		UPDATE alerts SET escalation_count = escalation_count + 1, escalated_at = $1
		WHERE id IN (SELECT id FROM due)
		RETURNING id, machine_id, machine_name, type, severity, message, metric_name,
		          current_value, threshold_value, timestamp, escalation_count`,
		now, c.after.Seconds(), c.repeat.Seconds(), c.max, escalationLookback.Seconds())
	if err != nil {
		return 0, fmt.Errorf("escalate alerts: %w", err)
	}
	var claimed []Alert
	var counts []int
	for rows.Next() {
		var a Alert
		var n int
		if err := rows.Scan(&a.ID, &a.MachineID, &a.MachineName, &a.Type, &a.Severity, &a.Message, &a.MetricName,
			&a.CurrentValue, &a.ThresholdValue, &a.Timestamp, &n); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scan escalated alert: %w", err)
		}
		claimed = append(claimed, a)
		counts = append(counts, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("escalate alerts rows: %w", err)
	}

	for i, a := range claimed {
		minutes := int(now.Sub(a.Timestamp).Minutes())
		a.Message = fmt.Sprintf("НЕ ПОДТВЕРЖДЕНО уже %d мин (повтор %d из %d). %s", minutes, counts[i], c.max, a.Message)
		s.notifier.Notify(a)
	}
	return len(claimed), nil
}

// RunEscalationLoop checks for due escalations every escalationCheckEvery
// until ctx ends.
func (s *Store) RunEscalationLoop(ctx context.Context) {
	ticker := time.NewTicker(escalationCheckEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := s.EscalateAlerts(ctx, time.Now()); err != nil && ctx.Err() == nil {
				logger.Error("escalate alerts failed", "error", err)
			}
		}
	}
}
