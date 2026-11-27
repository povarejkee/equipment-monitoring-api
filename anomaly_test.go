package main

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"
)

var (
	tempMetric = anomalyMetrics[0] // temperature: high and low
	loadMetric = anomalyMetrics[1] // load: high only
)

// testCfg keeps the production shape but lets a test fill the window with a
// handful of readings.
func testCfg() anomalyConfig {
	c := defaultAnomalyConfig
	c.minWindowCount = 5
	c.minWindowSpan = 40 * time.Second
	return c
}

func detectorWith(cfg anomalyConfig, machine string, am anomalyMetric, mean, std float64, buckets int) *anomalyDetector {
	d := newAnomalyDetector(cfg)
	d.setBaselines(map[metricKey]baseline{{machine, am.name}: {mean: mean, std: std, buckets: buckets}})
	return d
}

// feed sends n readings 4 s apart starting at t0 and returns every anomaly
// reported, with the time it was reported at.
func feed(d *anomalyDetector, machine string, am anomalyMetric, v float64, t0 time.Time, n int) ([]*anomaly, []time.Time) {
	var got []*anomaly
	var at []time.Time
	for i := 0; i < n; i++ {
		ts := t0.Add(time.Duration(i) * 4 * time.Second)
		if a := d.observe(machine, am, v, ts); a != nil {
			got = append(got, a)
			at = append(at, ts)
		}
	}
	return got, at
}

var t0 = time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)

func TestAnomaly_NeverFiresWithoutAUsableBaseline(t *testing.T) {
	cfg := testCfg()
	none := newAnomalyDetector(cfg)
	if got, _ := feed(none, "m1", tempMetric, 200, t0, 200); len(got) != 0 {
		t.Error("fired with no baseline at all")
	}
	young := detectorWith(cfg, "m1", tempMetric, 50, 2, cfg.minBuckets-1)
	if got, _ := feed(young, "m1", tempMetric, 200, t0, 200); len(got) != 0 {
		t.Error("fired on a baseline built from less than a day of history")
	}
}

func TestAnomaly_QuietWhileWithinTheNormalBand(t *testing.T) {
	d := detectorWith(testCfg(), "m1", tempMetric, 50, 2, 500)
	// 55 °C is 2.5σ above normal: unusual, but under the 3σ line.
	if got, _ := feed(d, "m1", tempMetric, 55, t0, 300); len(got) != 0 {
		t.Errorf("fired inside the band: %+v", got[0])
	}
}

func TestAnomaly_FiresOnceForASustainedDeparture(t *testing.T) {
	d := detectorWith(testCfg(), "m1", tempMetric, 50, 2, 500)

	got, at := feed(d, "m1", tempMetric, 62, t0, 100) // 12 °C = 6σ, for 400 s

	if len(got) != 1 {
		t.Fatalf("anomalies = %d, want exactly 1 (cooldown stops repeats)", len(got))
	}
	a := got[0]
	if a.machineID != "m1" || a.metric.name != "temperature" {
		t.Errorf("anomaly = %+v", a)
	}
	if math.Abs(a.value-62) > 0.001 || math.Abs(a.z-6) > 0.001 {
		t.Errorf("value/z = %v/%v, want 62 and 6σ", a.value, a.z)
	}
	if math.Abs(a.limit-56) > 0.001 { // 50 + 3×2
		t.Errorf("limit = %v, want 56 (the edge of the normal band)", a.limit)
	}
	// Not instant: needs the window to span 40 s and then 3 confirmations.
	if wait := at[0].Sub(t0); wait < 40*time.Second {
		t.Errorf("fired after %v, before the window was filled", wait)
	}
}

func TestAnomaly_ABriefSpikeIsAveragedAway(t *testing.T) {
	d := detectorWith(testCfg(), "m1", tempMetric, 50, 2, 500)
	feed(d, "m1", tempMetric, 50, t0, 60) // four quiet minutes
	// A 12-second spike to 90 °C (3 readings) among normal values.
	got, _ := feed(d, "m1", tempMetric, 90, t0.Add(240*time.Second), 3)
	more, _ := feed(d, "m1", tempMetric, 50, t0.Add(252*time.Second), 40)
	if len(got)+len(more) != 0 {
		t.Error("a 12-second spike raised an anomaly; that is what threshold alerts are for")
	}
}

// The window average crosses the 3σ line (56 °C) for exactly one check and
// then falls back: that is a blip, not an anomaly, and only the consecutive
// confirmations stand between the two.
func TestAnomaly_AnExcursionThatDoesNotLastIsNotConfirmed(t *testing.T) {
	d := detectorWith(testCfg(), "m1", tempMetric, 50, 2, 500)

	var fired []*anomaly
	at := t0
	send := func(v float64, n int) {
		for i := 0; i < n; i++ {
			if a := d.observe("m1", tempMetric, v, at); a != nil {
				fired = append(fired, a)
			}
			at = at.Add(4 * time.Second)
		}
	}
	send(50, 20) // window average 50
	send(80, 5)  // average climbs to exactly 56.0 on the 5th reading: z = 3, one breach
	send(50, 3)  // and slips back under the line

	if len(fired) != 0 {
		t.Errorf("fired %d time(s) for a single-check excursion", len(fired))
	}

	// Sustained, the same readings do fire.
	d2 := detectorWith(testCfg(), "m1", tempMetric, 50, 2, 500)
	at = t0
	d, fired = d2, nil
	send(50, 20)
	send(80, 12)
	if len(fired) != 1 {
		t.Errorf("a sustained excursion fired %d time(s), want 1", len(fired))
	}
}

func TestAnomaly_CooldownThenFiresAgainIfStillAbnormal(t *testing.T) {
	cfg := testCfg()
	d := detectorWith(cfg, "m1", tempMetric, 50, 2, 500)

	_, first := feed(d, "m1", tempMetric, 62, t0, 100)
	// 31 minutes later, still abnormal.
	later := t0.Add(31 * time.Minute)
	got, second := feed(d, "m1", tempMetric, 62, later, 100)

	if len(first) != 1 || len(got) != 1 {
		t.Fatalf("first=%d second=%d, want one anomaly in each period", len(first), len(got))
	}
	if second[0].Sub(first[0]) < cfg.cooldown {
		t.Errorf("repeated after %v, inside the %v cooldown", second[0].Sub(first[0]), cfg.cooldown)
	}
}

func TestAnomaly_DirectionRules(t *testing.T) {
	cfg := testCfg()
	if got, _ := feed(detectorWith(cfg, "m1", tempMetric, 50, 2, 500), "m1", tempMetric, 38, t0, 100); len(got) != 1 || got[0].z >= 0 || got[0].limit >= 50 {
		t.Errorf("temperature far below normal: %+v, want one low-side anomaly", got)
	}
	// Load dropping is normal operation (no workpiece), only a rise counts.
	if got, _ := feed(detectorWith(cfg, "m1", loadMetric, 60, 5, 500), "m1", loadMetric, 5, t0, 100); len(got) != 0 {
		t.Error("a load drop raised an anomaly")
	}
	if got, _ := feed(detectorWith(cfg, "m1", loadMetric, 60, 5, 500), "m1", loadMetric, 90, t0, 100); len(got) != 1 {
		t.Error("a load surge should raise an anomaly")
	}
}

func TestAnomaly_StdFloorStopsASteadyMetricFromBeingOverSensitive(t *testing.T) {
	cfg := testCfg()
	// The history was perfectly flat (std 0). A 0.5 °C wobble is 0.25σ with
	// the 2 °C floor, not infinity.
	if got, _ := feed(detectorWith(cfg, "m1", tempMetric, 50, 0, 500), "m1", tempMetric, 50.5, t0, 100); len(got) != 0 {
		t.Error("fired on a 0.5 °C wobble")
	}
	// But a real departure still fires: 7 °C = 3.5σ at the floor.
	if got, _ := feed(detectorWith(cfg, "m1", tempMetric, 50, 0, 500), "m1", tempMetric, 57, t0, 100); len(got) != 1 {
		t.Error("a 7 °C departure from a flat baseline should fire")
	}
}

func TestAnomaly_ForgetDropsAStaleWindow(t *testing.T) {
	d := detectorWith(testCfg(), "m1", tempMetric, 50, 2, 500)
	feed(d, "m1", tempMetric, 62, t0, 8) // window and streak partly built
	d.forget("m1")

	// After a restart the machine is normal again: must not inherit the
	// abnormal readings from before the stop.
	if got, _ := feed(d, "m1", tempMetric, 50, t0.Add(10*time.Minute), 100); len(got) != 0 {
		t.Error("stale pre-stop readings leaked into the new window")
	}
}

func TestAnomaly_MachinesAreIndependent(t *testing.T) {
	d := newAnomalyDetector(testCfg())
	d.setBaselines(map[metricKey]baseline{
		{"m1", "temperature"}: {50, 2, 500},
		{"m2", "temperature"}: {80, 2, 500},
	})
	// 62 °C is wildly abnormal for m1 but 18 °C *below* m2's normal.
	got1, _ := feed(d, "m1", tempMetric, 62, t0, 100)
	got2, _ := feed(d, "m2", tempMetric, 80, t0, 100)
	if len(got1) != 1 || len(got2) != 0 {
		t.Errorf("m1=%d m2=%d, want 1 and 0: each machine has its own normal", len(got1), len(got2))
	}
}

// ── baselines from history ───────────────────────────────────────────

func TestComputeBaselines_MeanStdAndExclusionOfRecentHistory(t *testing.T) {
	requireTestDB(t)
	seedOEEMachine(t, "m1", "ЧПУ-01", 40)
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	// Two days of 5-minute readings alternating 58/62 °C (mean 60, std 2),
	// load 40/60 (mean 50, std 10), vibration constant 1.5.
	for i := 0; i < 576; i++ {
		ts := now.Add(-48*time.Hour + time.Duration(i)*5*time.Minute)
		temp, load := 58.0, 40.0
		if i%2 == 1 {
			temp, load = 62, 60
		}
		mustExecTest(t, testPool, `INSERT INTO metric_history (machine_id, timestamp, temperature, load, output, vibration, power_consumption)
			VALUES ('m1', $1, $2, $3, 20, 1.5, 20)`, ts, temp, load)
	}
	// The last 20 minutes hold a wild anomaly: it must not be learned as normal.
	for i := 0; i < 5; i++ {
		mustExecTest(t, testPool, `INSERT INTO metric_history (machine_id, timestamp, temperature, load, output, vibration, power_consumption)
			VALUES ('m1', $1, 500, 500, 20, 50, 20)`, now.Add(-time.Duration(i+1)*4*time.Minute))
	}

	b, err := NewStore(testPool).computeBaselines(context.Background(), defaultAnomalyConfig, now)
	if err != nil {
		t.Fatal(err)
	}
	temp, load, vib := b[metricKey{"m1", "temperature"}], b[metricKey{"m1", "load"}], b[metricKey{"m1", "vibration"}]
	if math.Abs(temp.mean-60) > 0.01 || math.Abs(temp.std-2) > 0.01 {
		t.Errorf("temperature baseline = %+v, want mean 60 std 2", temp)
	}
	if math.Abs(load.mean-50) > 0.01 || math.Abs(load.std-10) > 0.01 {
		t.Errorf("load baseline = %+v, want mean 50 std 10", load)
	}
	if math.Abs(vib.mean-1.5) > 0.001 || vib.std > 0.001 {
		t.Errorf("vibration baseline = %+v, want mean 1.5 std 0", vib)
	}
	if temp.buckets < 570 || temp.buckets > 576 {
		t.Errorf("buckets = %d, want ~576 five-minute buckets", temp.buckets)
	}
}

func TestComputeBaselines_MachineWithNoHistoryHasNoBaseline(t *testing.T) {
	requireTestDB(t)
	seedOEEMachine(t, "m1", "ЧПУ-01", 40)
	b, err := NewStore(testPool).computeBaselines(context.Background(), defaultAnomalyConfig, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(b) != 0 {
		t.Errorf("baselines = %v, want none for a machine without history", b)
	}
}

// ── through Tick ─────────────────────────────────────────────────────

func tickCfg() anomalyConfig {
	c := defaultAnomalyConfig
	c.minWindowCount = 3
	c.minWindowSpan = 0
	c.confirmations = 2
	return c
}

func seedMachineAt(t *testing.T, temp float64, status string) {
	t.Helper()
	mustExecTest(t, testPool, `INSERT INTO machines
		(id, name, type, location, status, temperature, load, output, uptime, power_consumption, vibration, last_updated)
		VALUES ('m1', 'ЧПУ-01', 'cnc', 'Цех 1', $2, $1, 50, 20, 10, 20, 1, now())`, temp, status)
}

func tickN(t *testing.T, s *Store, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if _, err := s.Tick(); err != nil {
			t.Fatal(err)
		}
	}
}

func anomalyAlerts(t *testing.T) []Alert {
	t.Helper()
	rows, err := testPool.Query(context.Background(), `SELECT id, machine_id, type, severity, message, metric_name, current_value, threshold_value
		FROM alerts WHERE type='anomaly_detected' ORDER BY timestamp`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []Alert
	for rows.Next() {
		var a Alert
		if err := rows.Scan(&a.ID, &a.MachineID, &a.Type, &a.Severity, &a.Message, &a.MetricName, &a.CurrentValue, &a.ThresholdValue); err != nil {
			t.Fatal(err)
		}
		out = append(out, a)
	}
	return out
}

func TestTick_RaisesOneAnomalyAlertAndNotifies(t *testing.T) {
	requireTestDB(t)
	seedMachineAt(t, 70, "running") // normal for this machine is 40 ± 2
	store := NewStore(testPool)
	store.anomalies = detectorWith(tickCfg(), "m1", tempMetric, 40, 2, 500)
	fake := &fakeNotifier{}
	store.SetNotifier(fake)

	tickN(t, store, 12)

	got := anomalyAlerts(t)
	if len(got) != 1 {
		t.Fatalf("anomaly alerts = %d, want exactly 1 (open alert + cooldown stop repeats)", len(got))
	}
	a := got[0]
	if a.Severity != SeverityWarning || a.MetricName != "temperature" || a.MachineID != "m1" {
		t.Errorf("alert = %+v", a)
	}
	if a.ThresholdValue != 46 { // mean 40 + 3 × std 2
		t.Errorf("limit = %v, want 46", a.ThresholdValue)
	}
	if !strings.Contains(a.Message, "аномалия") || !strings.Contains(a.Message, "ЧПУ-01") || !strings.Contains(a.Message, "40.0 ± 2.0") {
		t.Errorf("message = %q", a.Message)
	}
	if n := len(fake.all()); n != 1 || fake.all()[0].Type != AlertAnomalyDetected {
		t.Errorf("notified %d alerts, want exactly the anomaly", n)
	}
}

func TestTick_NoAnomalyAlertWhenTheMetricAlreadyHasAnOpenAlert(t *testing.T) {
	requireTestDB(t)
	seedMachineAt(t, 70, "running")
	mustExecTest(t, testPool, `INSERT INTO alerts (id, machine_id, machine_name, type, severity, message, metric_name, current_value, threshold_value, timestamp)
		VALUES ('open', 'm1', 'ЧПУ-01', 'threshold_exceeded', 'warning', 'x', 'temperature', 85, 80, now())`)
	store := NewStore(testPool)
	store.anomalies = detectorWith(tickCfg(), "m1", tempMetric, 40, 2, 500)

	tickN(t, store, 12)

	if n := len(anomalyAlerts(t)); n != 0 {
		t.Errorf("anomaly alerts = %d, want 0: the open threshold alert already covers it", n)
	}
}

func TestTick_NoAnomalyAlertsForAStoppedMachine(t *testing.T) {
	requireTestDB(t)
	seedMachineAt(t, 70, "maintenance")
	store := NewStore(testPool)
	store.anomalies = detectorWith(tickCfg(), "m1", tempMetric, 40, 2, 500)

	tickN(t, store, 12)

	if n := len(anomalyAlerts(t)); n != 0 {
		t.Errorf("anomaly alerts = %d for a machine in maintenance, want 0", n)
	}
}

func TestTick_NoAnomalyAlertForANormalMachine(t *testing.T) {
	requireTestDB(t)
	seedMachineAt(t, 40, "running")
	store := NewStore(testPool)
	store.anomalies = detectorWith(tickCfg(), "m1", tempMetric, 40, 2, 500)

	tickN(t, store, 12)

	if n := len(anomalyAlerts(t)); n != 0 {
		t.Errorf("anomaly alerts = %d for a machine at its normal, want 0", n)
	}
}

func TestRefreshBaselines_FeedsTheDetector(t *testing.T) {
	requireTestDB(t)
	seedOEEMachine(t, "m1", "ЧПУ-01", 40)
	now := time.Now()
	for i := 0; i < 400; i++ {
		mustExecTest(t, testPool, `INSERT INTO metric_history (machine_id, timestamp, temperature, load, output, vibration, power_consumption)
			VALUES ('m1', $1, 50, 50, 20, 1, 20)`, now.Add(-time.Hour-time.Duration(i)*5*time.Minute))
	}
	store := NewStore(testPool)
	if err := store.RefreshBaselines(context.Background()); err != nil {
		t.Fatal(err)
	}
	b := store.anomalies.baselines[metricKey{"m1", "temperature"}]
	if b.buckets < 390 || math.Abs(b.mean-50) > 0.01 {
		t.Errorf("baseline = %+v, want ~400 buckets around 50", b)
	}
}

// ── Telegram routing ─────────────────────────────────────────────────

func TestTelegram_AnomaliesAreSentEvenWhenOnlyCriticalsAreWanted(t *testing.T) {
	n := newTestTelegram("http://unused", SeverityCritical)
	n.notifyAnomalies = true
	anomalyWarning := criticalAlert()
	anomalyWarning.Severity, anomalyWarning.Type = SeverityWarning, AlertAnomalyDetected
	plainWarning := criticalAlert()
	plainWarning.Severity, plainWarning.Type = SeverityWarning, AlertThresholdExceeded

	n.Notify(plainWarning)
	if len(n.queue) != 0 {
		t.Error("an ordinary warning must still be filtered out")
	}
	n.Notify(anomalyWarning)
	if len(n.queue) != 1 {
		t.Error("an anomaly should be sent despite the critical-only minimum")
	}
	if text := formatTelegramAlert(anomalyWarning); !strings.HasPrefix(text, "Аномалия:") {
		t.Errorf("message = %q, want it labelled Аномалия", text)
	}

	off := newTestTelegram("http://unused", SeverityCritical)
	off.notifyAnomalies = false
	off.Notify(anomalyWarning)
	if len(off.queue) != 0 {
		t.Error("TELEGRAM_NOTIFY_ANOMALIES=false must stop anomaly messages")
	}
}

func TestTelegram_AnomalySettingComesFromTheEnvironment(t *testing.T) {
	t.Setenv("TELEGRAM_BOT_TOKEN", "tok")
	t.Setenv("TELEGRAM_CHAT_ID", "42")
	if !NewTelegramNotifierFromEnv().Status().NotifyAnomalies {
		t.Error("anomalies should be on by default")
	}
	t.Setenv("TELEGRAM_NOTIFY_ANOMALIES", "false")
	if NewTelegramNotifierFromEnv().Status().NotifyAnomalies {
		t.Error("TELEGRAM_NOTIFY_ANOMALIES=false should turn them off")
	}
}

func TestTelegram_AnomalyMessagesAreCappedPerHourButCriticalsAreNot(t *testing.T) {
	n := newTestTelegram("http://unused", SeverityCritical)
	n.notifyAnomalies = true
	anomalyWarning := criticalAlert()
	anomalyWarning.Severity, anomalyWarning.Type = SeverityWarning, AlertAnomalyDetected

	for i := 0; i < maxAnomalyMessagesPerHour+15; i++ {
		n.Notify(anomalyWarning)
	}
	if len(n.queue) != maxAnomalyMessagesPerHour {
		t.Errorf("queued %d anomaly messages, want the hourly cap of %d", len(n.queue), maxAnomalyMessagesPerHour)
	}

	// A critical still goes through while the anomaly budget is spent.
	before := len(n.queue)
	n.Notify(criticalAlert())
	if len(n.queue) != before+1 {
		t.Error("a critical alert must never be held back by the anomaly cap")
	}
}

func TestTelegram_AnomalyBudgetRecoversAfterAnHour(t *testing.T) {
	n := newTestTelegram("http://unused", SeverityCritical)
	start := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	for i := 0; i < maxAnomalyMessagesPerHour; i++ {
		if !n.allowAnomaly(start.Add(time.Duration(i) * time.Minute)) {
			t.Fatalf("send %d refused inside the budget", i)
		}
	}
	if n.allowAnomaly(start.Add(30 * time.Minute)) {
		t.Error("budget should be spent within the hour")
	}
	if !n.allowAnomaly(start.Add(61 * time.Minute)) {
		t.Error("budget should recover once the oldest sends are over an hour old")
	}
}
