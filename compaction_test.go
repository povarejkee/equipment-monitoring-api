package main

import (
	"context"
	"math"
	"testing"
	"time"
)

func rawCount(t *testing.T) int64 {
	t.Helper()
	var n int64
	if err := testPool.QueryRow(context.Background(), `SELECT COUNT(*) FROM metric_history`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func rollupTotals(t *testing.T) (rows, samples int64, outputSum float64) {
	t.Helper()
	if err := testPool.QueryRow(context.Background(),
		`SELECT COUNT(*), COALESCE(SUM(samples),0)::bigint, COALESCE(SUM(output_sum),0) FROM metric_history_5m`).Scan(&rows, &samples, &outputSum); err != nil {
		t.Fatal(err)
	}
	return
}

// seedOldHistory writes `perDay` days of 20-second samples ending `endAgo`
// ago, with a rate that varies by hour so a wrong fold would show.
func seedOldHistory(t *testing.T, machine string, days int, endAgo time.Duration) (count int, outputSum float64) {
	t.Helper()
	end := time.Now().Add(-endAgo)
	start := end.Add(-time.Duration(days) * 24 * time.Hour)
	for ts := start; ts.Before(end); ts = ts.Add(20 * time.Second) {
		rate := 10 + float64(ts.Hour())
		mustExecTest(t, testPool, `INSERT INTO metric_history (machine_id, timestamp, temperature, load, output, vibration, power_consumption)
			VALUES ($1, $2, $3, 50, $4, 1.5, 20)`, machine, ts, 40+float64(ts.Minute())/10, rate)
		count++
		outputSum += rate
	}
	return
}

func TestCompaction_FoldsOldRowsAndPreservesEverySum(t *testing.T) {
	requireTestDB(t)
	seedOEEMachine(t, "m1", "ЧПУ-01", 40)
	oldN, oldOut := seedOldHistory(t, "m1", 1, 72*time.Hour)                // 3 days old: must be folded
	insertSamples(t, "m1", time.Now().Add(-time.Hour), time.Minute, 30, 33) // recent: must stay raw

	moved, err := NewStore(testPool).CompactMetricHistory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if moved != int64(oldN) {
		t.Errorf("compacted %d rows, want the %d old ones", moved, oldN)
	}
	if n := rawCount(t); n != 30 {
		t.Errorf("raw rows left = %d, want only the 30 recent ones", n)
	}
	rows, samples, outSum := rollupTotals(t)
	if samples != int64(oldN) {
		t.Errorf("rollup holds %d samples, want %d: nothing may be lost or counted twice", samples, oldN)
	}
	if math.Abs(outSum-oldOut) > 0.001 {
		t.Errorf("rollup output sum = %v, want %v", outSum, oldOut)
	}
	if want := int64(24 * 12); rows < want || rows > want+1 { // one 5-minute bucket per 5 minutes of a day
		t.Errorf("rollup rows = %d, want ~%d (a day of 5-minute buckets)", rows, want)
	}
}

func TestCompaction_IsIdempotent(t *testing.T) {
	requireTestDB(t)
	seedOEEMachine(t, "m1", "ЧПУ-01", 40)
	seedOldHistory(t, "m1", 1, 72*time.Hour)
	s := NewStore(testPool)

	if _, err := s.CompactMetricHistory(context.Background()); err != nil {
		t.Fatal(err)
	}
	r1, s1, o1 := rollupTotals(t)
	moved, err := s.CompactMetricHistory(context.Background())
	if err != nil || moved != 0 {
		t.Fatalf("second run moved %d rows (%v), want 0", moved, err)
	}
	r2, s2, o2 := rollupTotals(t)
	if r1 != r2 || s1 != s2 || o1 != o2 {
		t.Errorf("a second run changed the totals: %d/%d/%v -> %d/%d/%v", r1, s1, o1, r2, s2, o2)
	}
}

func TestCompaction_LeavesRecentRowsAloneAndHandlesNoData(t *testing.T) {
	requireTestDB(t)
	seedOEEMachine(t, "m1", "ЧПУ-01", 40)
	s := NewStore(testPool)
	if n, err := s.CompactMetricHistory(context.Background()); err != nil || n != 0 {
		t.Fatalf("empty table: moved %d (%v)", n, err)
	}
	insertSamples(t, "m1", time.Now().Add(-47*time.Hour), time.Minute, 20, 5) // inside the raw window
	if n, _ := s.CompactMetricHistory(context.Background()); n != 0 {
		t.Errorf("compacted %d rows that are inside the 48 h raw window", n)
	}
	if rawCount(t) != 20 {
		t.Error("raw rows inside the window were touched")
	}
}

// A bucket cut by the cutoff is finished by a later run, adding to the
// existing row instead of replacing it.
func TestCompaction_MergesIntoAnExistingBucket(t *testing.T) {
	requireTestDB(t)
	seedOEEMachine(t, "m1", "ЧПУ-01", 40)
	bucket := time.Now().Add(-100 * time.Hour).Truncate(rollupBucket)
	mustExecTest(t, testPool, `INSERT INTO metric_history_5m (machine_id, bucket_start, samples, output_sum, temp_sum, load_sum, vib_sum, power_sum)
		VALUES ('m1', $1, 10, 100, 500, 400, 15, 200)`, bucket)
	mustExecTest(t, testPool, `INSERT INTO metric_history (machine_id, timestamp, temperature, load, output, vibration, power_consumption)
		VALUES ('m1', $1, 50, 40, 10, 1.5, 20), ('m1', $2, 50, 40, 10, 1.5, 20)`, bucket.Add(time.Minute), bucket.Add(2*time.Minute))

	if _, err := NewStore(testPool).CompactMetricHistory(context.Background()); err != nil {
		t.Fatal(err)
	}
	var samples int64
	var out float64
	if err := testPool.QueryRow(context.Background(),
		`SELECT samples, output_sum FROM metric_history_5m WHERE machine_id='m1' AND bucket_start=$1`, bucket).Scan(&samples, &out); err != nil {
		t.Fatal(err)
	}
	if samples != 12 || out != 120 {
		t.Errorf("merged bucket = %d samples / %v output, want 12 / 120", samples, out)
	}
}

// The property that matters: every number derived from history is the same
// whether it is read from raw rows or from the compacted buckets.
func TestCompaction_DoesNotChangeReportsOEEOrBaselines(t *testing.T) {
	requireTestDB(t)
	seedOEEMachine(t, "m1", "ЧПУ-01", 50)
	seedOEEMachine(t, "m2", "ЧПУ-02", 50)
	msk, _ := time.LoadLocation("Europe/Moscow")
	now := time.Now().In(msk)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, msk)
	from := today.AddDate(0, 0, -9) // 9 full days back: well beyond the 48 h raw window

	for _, m := range []string{"m1", "m2"} {
		off := 0.0
		if m == "m2" {
			off = 7
		}
		for ts := from; ts.Before(now); ts = ts.Add(90 * time.Second) {
			rate := 20 + off + float64(ts.In(msk).Hour())/2
			mustExecTest(t, testPool, `INSERT INTO metric_history (machine_id, timestamp, temperature, load, output, vibration, power_consumption)
				VALUES ($1, $2, $3, $4, $5, $6, 20)`, m, ts, 50+float64(ts.Hour()), 40+float64(ts.Minute())/3, rate, 1+float64(ts.Minute())/30)
		}
	}
	mustExecTest(t, testPool, `INSERT INTO downtimes (id, machine_id, start_time, end_time, duration, reason)
		VALUES ('d1', 'm1', $1, $2, 300, 'x')`, from.Add(30*time.Hour), from.Add(35*time.Hour))

	store := NewStore(testPool)
	machines, _ := store.Machines()
	snapshot := func() (ReportData, OEEReport, ShiftReport, map[metricKey]baseline, []MetricHistoryPoint) {
		rep, err := store.GenerateReport(ReportParams{DateFrom: from, DateTo: today.AddDate(0, 0, 1), GroupBy: "day"}, now)
		if err != nil {
			t.Fatal(err)
		}
		oee, err := store.GenerateOEEReport(from, today, machines, msk, now)
		if err != nil {
			t.Fatal(err)
		}
		sh, err := store.GenerateShiftReport(from, today, machines, msk, now)
		if err != nil {
			t.Fatal(err)
		}
		base, err := store.computeBaselines(context.Background(), defaultAnomalyConfig, now)
		if err != nil {
			t.Fatal(err)
		}
		hist, err := store.History("m1", 24*7) // weekly chart, mostly in compacted territory
		if err != nil {
			t.Fatal(err)
		}
		return rep, oee, sh, base, hist
	}

	repBefore, oeeBefore, shBefore, baseBefore, histBefore := snapshot()
	moved, err := store.CompactMetricHistory(context.Background())
	if err != nil || moved == 0 {
		t.Fatalf("compaction moved %d rows (%v)", moved, err)
	}
	repAfter, oeeAfter, shAfter, baseAfter, histAfter := snapshot()

	if repBefore.Summary != repAfter.Summary {
		t.Errorf("report summary changed:\nbefore %+v\nafter  %+v", repBefore.Summary, repAfter.Summary)
	}
	for i := range repBefore.TimeSeries {
		b, a := repBefore.TimeSeries[i], repAfter.TimeSeries[i]
		if b.Output != a.Output || b.AvgLoad != a.AvgLoad || b.AvgTemperature != a.AvgTemperature || b.Uptime != a.Uptime {
			t.Errorf("report day %d changed: %+v -> %+v", i, b, a)
		}
	}
	for i := range repBefore.MachineBreakdown {
		if repBefore.MachineBreakdown[i] != repAfter.MachineBreakdown[i] {
			t.Errorf("machine row %d changed: %+v -> %+v", i, repBefore.MachineBreakdown[i], repAfter.MachineBreakdown[i])
		}
	}
	if oeeBefore.Summary != oeeAfter.Summary {
		t.Errorf("OEE changed: %+v -> %+v", oeeBefore.Summary, oeeAfter.Summary)
	}
	for i := range oeeBefore.Machines {
		if oeeBefore.Machines[i].OEEFigures != oeeAfter.Machines[i].OEEFigures {
			t.Errorf("OEE machine %d changed", i)
		}
	}
	for i := range shBefore.Shifts {
		if shBefore.Shifts[i].TotalOutput != shAfter.Shifts[i].TotalOutput || shBefore.Shifts[i].AvgLoad != shAfter.Shifts[i].AvgLoad {
			t.Errorf("shift %d changed: %+v -> %+v", i, shBefore.Shifts[i].TotalOutput, shAfter.Shifts[i].TotalOutput)
		}
	}
	// Baselines use a sliding 7-day window, and a compacted bucket is stamped
	// with its start, so the one 5-minute bucket sitting on the window's edge
	// can fall in or out: allow one bucket of difference and a tiny drift,
	// nothing more.
	for k, b := range baseBefore {
		a := baseAfter[k]
		if d := a.buckets - b.buckets; d < -1 || d > 1 ||
			math.Abs(a.mean-b.mean) > 0.01*math.Max(1, math.Abs(b.mean)) || math.Abs(a.std-b.std) > 0.01*math.Max(1, b.std) {
			t.Errorf("baseline %v changed: %+v -> %+v", k, b, a)
		}
	}
	if len(histBefore) == 0 || len(histBefore) > historyTargetPoints+2 || len(histAfter) > historyTargetPoints+2 {
		t.Errorf("history points before/after = %d/%d, want bounded near %d", len(histBefore), len(histAfter), historyTargetPoints)
	}
	// History's window slides with the clock between the two calls, so match
	// points by timestamp and leave out the first few at the moving edge.
	afterByTime := make(map[time.Time]MetricHistoryPoint, len(histAfter))
	for _, p := range histAfter {
		afterByTime[p.Timestamp] = p
	}
	matched := 0
	for i, b := range histBefore {
		a, ok := afterByTime[b.Timestamp]
		if !ok {
			continue
		}
		matched++
		if i >= 3 && (a.Temperature != b.Temperature || a.Output != b.Output || a.Load != b.Load || a.Vibration != b.Vibration) {
			t.Errorf("history point at %v changed: %+v -> %+v", b.Timestamp, b, a)
			break
		}
	}
	if matched < len(histBefore)*95/100 {
		t.Errorf("only %d of %d history points survived compaction", matched, len(histBefore))
	}
	if repAfter.Summary.TotalOutput == 0 {
		t.Error("the test data produced nothing — the comparison proves nothing")
	}
}

func TestPruneMetricHistory_AppliesRetentionToRawAndRollups(t *testing.T) {
	requireTestDB(t)
	seedOEEMachine(t, "m1", "ЧПУ-01", 40)
	mustExecTest(t, testPool, `INSERT INTO metric_history (machine_id, timestamp, temperature, load, output, vibration, power_consumption)
		VALUES ('m1', now() - interval '40 days', 1,1,1,1,1), ('m1', now() - interval '1 day', 1,1,1,1,1)`)
	mustExecTest(t, testPool, `INSERT INTO metric_history_5m (machine_id, bucket_start, samples, output_sum, temp_sum, load_sum, vib_sum, power_sum)
		VALUES ('m1', now() - interval '500 days', 1,1,1,1,1,1), ('m1', now() - interval '100 days', 1,1,1,1,1,1)`)

	n, err := NewStore(testPool).PruneMetricHistory(context.Background())
	if err != nil || n != 2 {
		t.Fatalf("pruned %d (%v), want the 40-day-old raw row and the 500-day-old rollup", n, err)
	}
	if rawCount(t) != 1 {
		t.Error("the recent raw row should survive")
	}
	if rows, _, _ := rollupTotals(t); rows != 1 {
		t.Errorf("rollup rows left = %d, want the 100-day-old one (kept 400 days)", rows)
	}
}

func TestHistoryStep_KeepsPointsBoundedAndNeverSplitsARollupBucket(t *testing.T) {
	for _, hours := range []int{1, 6, 24, 24 * 7, 24 * 30, 24 * 365, maxHistoryHours} {
		step := historyStep(hours)
		points := hours * 3600 / step
		if points > historyTargetPoints+10 {
			t.Errorf("%d h -> step %d s = %d points, want at most ~%d", hours, step, points, historyTargetPoints)
		}
		if step >= 300 && step%300 != 0 {
			t.Errorf("%d h -> step %d s is not a multiple of the 5-minute bucket", hours, step)
		}
		if step < 60 && step%4 != 0 {
			t.Errorf("%d h -> step %d s should be a multiple of the 4 s tick", hours, step)
		}
	}
	if historyStep(1) < 4 {
		t.Error("step below the 4 s tick makes no sense")
	}
}

func TestHistory_ClampsAbsurdRangesAndCoversCompactedData(t *testing.T) {
	requireTestDB(t)
	seedOEEMachine(t, "m1", "ЧПУ-01", 40)
	seedOldHistory(t, "m1", 1, 120*time.Hour) // 5 days old, then compacted
	s := NewStore(testPool)
	if _, err := s.CompactMetricHistory(context.Background()); err != nil {
		t.Fatal(err)
	}

	// 3,000,000 hours overflows time.Duration to a negative value, which
	// would put the cutoff in the future and silently return nothing.
	all, err := s.History("m1", 3_000_000)
	if err != nil || len(all) == 0 {
		t.Errorf("an absurd range must be clamped to the retention window and still return data: %d points (%v)", len(all), err)
	}
	week, err := s.History("m1", 24*7)
	if err != nil || len(week) == 0 {
		t.Fatalf("7-day history = %d points (%v): compacted data must still be visible", len(week), err)
	}
	day, _ := s.History("m1", 24)
	if len(day) != 0 {
		t.Errorf("24 h history = %d points, want none (the data is 5 days old)", len(day))
	}
}
