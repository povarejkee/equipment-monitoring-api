package main

import (
	"context"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// ── anomaly detection ────────────────────────────────────────────────
//
// A threshold alert only fires once a reading is already near the limit.
// An anomaly alert fires when a machine departs from ITS OWN normal — a
// bearing that runs 10 °C hotter than it did all month is a problem long
// before it reaches 80 °C.
//
// Method: for each machine and metric a baseline (mean and standard
// deviation) is learned from the last 7 days of history, in 5-minute
// averages and excluding the most recent 30 minutes (so an ongoing
// anomaly isn't learned as normal). Live readings are averaged over a
// 5-minute window and compared with the baseline: an anomaly is reported
// when that average sits more than anomalySigma standard deviations away
// for several consecutive checks. Deliberate limits: no time-of-day
// seasonality, and a sustained shift counts as an anomaly until the
// baseline absorbs it.

type anomalyMetric struct {
	name, label, unit string
	// floor is the smallest standard deviation we will divide by: a very
	// steady metric must not turn a harmless 0.1° wobble into "10σ".
	floor     float64
	high, low bool // which directions are anomalous
}

var anomalyMetrics = []anomalyMetric{
	{name: "temperature", label: "Температура", unit: "°C", floor: 2, high: true, low: true},
	{name: "load", label: "Нагрузка", unit: "%", floor: 5, high: true},
	{name: "vibration", label: "Вибрация", unit: "мм/с", floor: 0.3, high: true},
}

type anomalyConfig struct {
	sigma          float64       // |z| at or above this is anomalous
	window         time.Duration // live averaging window
	minWindowSpan  time.Duration // how much of the window must be filled before judging
	minWindowCount int
	confirmations  int           // consecutive anomalous checks required
	cooldown       time.Duration // after raising, stay quiet for this long per machine+metric
	minBuckets     int           // baseline needs at least this many 5-min buckets
	lookback       time.Duration
	exclude        time.Duration // most recent history left out of the baseline
	refreshEvery   time.Duration
}

var defaultAnomalyConfig = anomalyConfig{
	sigma:          3,
	window:         5 * time.Minute,
	minWindowSpan:  2 * time.Minute,
	minWindowCount: 20,
	confirmations:  3,
	cooldown:       30 * time.Minute,
	minBuckets:     288, // one day of 5-minute buckets
	lookback:       7 * 24 * time.Hour,
	exclude:        30 * time.Minute,
	refreshEvery:   15 * time.Minute,
}

type baseline struct {
	mean, std float64
	buckets   int
}

type metricKey struct{ machine, metric string }

type reading struct {
	at time.Time
	v  float64
}

// anomaly is what observe reports when a reading has been abnormal for long
// enough.
type anomaly struct {
	machineID string
	metric    anomalyMetric
	value     float64 // the 5-minute average
	mean, std float64
	z         float64
	limit     float64 // the edge of the normal band that was crossed
}

// anomalyDetector holds the pure detection state. It takes the time as an
// argument so it can be tested without a clock.
type anomalyDetector struct {
	mu        sync.Mutex
	cfg       anomalyConfig
	baselines map[metricKey]baseline
	windows   map[metricKey][]reading
	streaks   map[metricKey]int
	quietTill map[metricKey]time.Time
}

func newAnomalyDetector(cfg anomalyConfig) *anomalyDetector {
	return &anomalyDetector{
		cfg:       cfg,
		baselines: make(map[metricKey]baseline),
		windows:   make(map[metricKey][]reading),
		streaks:   make(map[metricKey]int),
		quietTill: make(map[metricKey]time.Time),
	}
}

func (d *anomalyDetector) setBaselines(b map[metricKey]baseline) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.baselines = b
}

// forget drops a machine's live state — call when it stops, so a stale
// window from before the stop isn't mixed with readings after the restart.
func (d *anomalyDetector) forget(machineID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, am := range anomalyMetrics {
		k := metricKey{machineID, am.name}
		delete(d.windows, k)
		delete(d.streaks, k)
	}
}

// observe records one live reading and reports an anomaly if it has just
// been confirmed. It returns nil in every other case.
func (d *anomalyDetector) observe(machineID string, am anomalyMetric, v float64, at time.Time) *anomaly {
	d.mu.Lock()
	defer d.mu.Unlock()
	k := metricKey{machineID, am.name}

	// Keep the last `window` of readings.
	w := append(d.windows[k], reading{at, v})
	cut := 0
	for cut < len(w) && at.Sub(w[cut].at) > d.cfg.window {
		cut++
	}
	w = w[cut:]
	d.windows[k] = w

	b, ok := d.baselines[k]
	if !ok || b.buckets < d.cfg.minBuckets {
		return nil
	}
	if len(w) < d.cfg.minWindowCount || w[len(w)-1].at.Sub(w[0].at) < d.cfg.minWindowSpan {
		d.streaks[k] = 0
		return nil
	}

	var sum float64
	for _, r := range w {
		sum += r.v
	}
	avg := sum / float64(len(w))
	std := math.Max(b.std, am.floor)
	z := (avg - b.mean) / std

	abnormal := (am.high && z >= d.cfg.sigma) || (am.low && z <= -d.cfg.sigma)
	if !abnormal {
		d.streaks[k] = 0
		return nil
	}
	d.streaks[k]++
	if d.streaks[k] < d.cfg.confirmations || at.Before(d.quietTill[k]) {
		return nil
	}

	limit := b.mean + d.cfg.sigma*std
	if z < 0 {
		limit = b.mean - d.cfg.sigma*std
	}
	d.quietTill[k] = at.Add(d.cfg.cooldown)
	d.streaks[k] = 0
	return &anomaly{machineID: machineID, metric: am, value: avg, mean: b.mean, std: std, z: z, limit: limit}
}

// ── baselines from history ───────────────────────────────────────────

// computeBaselines learns each machine's normal from [now-lookback,
// now-exclude), as mean and population standard deviation of 5-minute
// averages. Works on raw and compacted history alike (metric_samples).
func (s *Store) computeBaselines(ctx context.Context, cfg anomalyConfig, now time.Time) (map[metricKey]baseline, error) {
	rows, err := s.pool.Query(ctx, `
		WITH b AS (
			SELECT machine_id, floor(extract(epoch FROM "timestamp") / 300) AS bk,
				SUM(temp_sum) / SUM(samples) AS temperature,
				SUM(load_sum) / SUM(samples) AS load,
				SUM(vib_sum)  / SUM(samples) AS vibration
			FROM metric_samples
			WHERE "timestamp" >= $1 AND "timestamp" < $2
			GROUP BY machine_id, bk
		)
		SELECT machine_id, COUNT(*),
			COALESCE(AVG(temperature), 0), COALESCE(STDDEV_POP(temperature), 0),
			COALESCE(AVG(load), 0),        COALESCE(STDDEV_POP(load), 0),
			COALESCE(AVG(vibration), 0),   COALESCE(STDDEV_POP(vibration), 0)
		FROM b GROUP BY machine_id`, now.Add(-cfg.lookback), now.Add(-cfg.exclude))
	if err != nil {
		return nil, fmt.Errorf("compute baselines: %w", err)
	}
	defer rows.Close()
	out := make(map[metricKey]baseline)
	for rows.Next() {
		var id string
		var n int
		var tm, ts, lm, ls, vm, vs float64
		if err := rows.Scan(&id, &n, &tm, &ts, &lm, &ls, &vm, &vs); err != nil {
			return nil, fmt.Errorf("scan baselines: %w", err)
		}
		out[metricKey{id, "temperature"}] = baseline{tm, ts, n}
		out[metricKey{id, "load"}] = baseline{lm, ls, n}
		out[metricKey{id, "vibration"}] = baseline{vm, vs, n}
	}
	return out, rows.Err()
}

// RefreshBaselines recomputes the baselines the detector compares against.
func (s *Store) RefreshBaselines(ctx context.Context) error {
	b, err := s.computeBaselines(ctx, s.anomalies.cfg, time.Now())
	if err != nil {
		return err
	}
	s.anomalies.setBaselines(b)
	return nil
}

// RunBaselineLoop refreshes baselines now and then periodically until ctx
// ends. It runs off the Tick path so a slow history query can't stall the
// 4-second live loop.
func (s *Store) RunBaselineLoop(ctx context.Context) {
	refresh := func() {
		rctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		if err := s.RefreshBaselines(rctx); err != nil && ctx.Err() == nil {
			logger.Error("refresh anomaly baselines failed", "error", err)
		}
	}
	refresh()
	ticker := time.NewTicker(s.anomalies.cfg.refreshEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			refresh()
		}
	}
}

// ── raising alerts ───────────────────────────────────────────────────

func metricReading(m *Machine, metric string) (float64, bool) {
	return thresholdMetricValue(m, metric)
}

// checkAnomalyAlerts feeds a machine's fresh readings to the detector and
// persists an anomaly_detected alert for each confirmed anomaly, unless the
// metric already has an open (unacknowledged) alert — a threshold alert
// already says the same thing, and a second anomaly would be a duplicate.
func (s *Store) checkAnomalyAlerts(ctx context.Context, tx pgx.Tx, m *Machine, now time.Time) []Alert {
	var created []Alert
	for _, am := range anomalyMetrics {
		v, ok := metricReading(m, am.name)
		if !ok {
			continue
		}
		a := s.anomalies.observe(m.ID, am, v, now)
		if a == nil {
			continue
		}

		var open bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM alerts WHERE machine_id=$1 AND metric_name=$2 AND acknowledged=false)`,
			m.ID, am.name).Scan(&open); err != nil {
			logger.Error("tick: check open alert for anomaly", "error", err, "machineId", m.ID, "metric", am.name)
			continue
		}
		if open {
			continue
		}

		dir := "выше"
		if a.z < 0 {
			dir = "ниже"
		}
		message := fmt.Sprintf("%s: аномалия — %s %.1f %s %s обычного (норма %.1f ± %.1f %s, отклонение %.1fσ)",
			m.Name, am.label, a.value, am.unit, dir, a.mean, a.std, am.unit, math.Abs(a.z))
		alert := Alert{
			ID: newAlertID(), MachineID: m.ID, MachineName: m.Name, Type: AlertAnomalyDetected, Severity: SeverityWarning,
			Message: message, MetricName: am.name, CurrentValue: round1(a.value), ThresholdValue: round1(a.limit), Timestamp: now,
		}
		if _, err := tx.Exec(ctx, `INSERT INTO alerts
			(id, machine_id, machine_name, type, severity, message, metric_name, current_value, threshold_value, timestamp, acknowledged)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,false)`,
			alert.ID, alert.MachineID, alert.MachineName, alert.Type, alert.Severity, alert.Message, alert.MetricName,
			alert.CurrentValue, alert.ThresholdValue, alert.Timestamp); err != nil {
			logger.Error("tick: insert anomaly alert", "error", err, "machineId", m.ID, "metric", am.name)
			continue
		}
		created = append(created, alert)
	}
	return created
}
