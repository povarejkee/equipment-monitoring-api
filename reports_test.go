package main

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestProducedParts_IsMeanRateTimesRunningHours(t *testing.T) {
	// 30 parts/h over 4 running hours (240 min window, 0 down) = 120.
	if got := producedParts(300, 10, 240, 0); got != 120 {
		t.Errorf("producedParts = %v, want 120", got)
	}
	// Downtime shortens the running time: 240 − 60 = 180 min = 3 h → 90.
	if got := producedParts(300, 10, 240, 60); got != 90 {
		t.Errorf("with downtime = %v, want 90", got)
	}
	if got := producedParts(300, 0, 240, 0); got != 0 {
		t.Errorf("no samples = %v, want 0 (a machine that never ran made nothing)", got)
	}
	if got := producedParts(300, 10, 60, 120); got != 0 {
		t.Errorf("downtime beyond the window = %v, want 0, never negative", got)
	}
}

func TestReportWindow_IncludesTheLastPickedDayInPlantTime(t *testing.T) {
	msk, _ := time.LoadLocation("Europe/Moscow")
	// The frontend sends the picked calendar dates as UTC midnight.
	from, to, err := reportWindow(
		time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 10, 7, 0, 0, 0, 0, time.UTC), msk)
	if err != nil {
		t.Fatal(err)
	}
	if !from.Equal(time.Date(2026, 10, 1, 0, 0, 0, 0, msk)) {
		t.Errorf("from = %v, want 1 Oct 00:00 MSK", from)
	}
	if !to.Equal(time.Date(2026, 10, 8, 0, 0, 0, 0, msk)) {
		t.Errorf("to = %v, want 8 Oct 00:00 MSK (the 7th is included)", to)
	}
}

func TestReportWindow_RejectsBadRanges(t *testing.T) {
	d := func(day int) time.Time { return time.Date(2026, 10, day, 0, 0, 0, 0, time.UTC) }
	cases := map[string][2]time.Time{
		"missing dates":   {{}, d(5)},
		"reversed":        {d(10), d(1)},
		"over a year":     {time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC), d(5)},
		"year-one origin": {time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC), d(5)},
	}
	for name, c := range cases {
		if _, _, err := reportWindow(c[0], c[1], time.UTC); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	if _, _, err := reportWindow(d(5), d(5), time.UTC); err != nil {
		t.Errorf("a single day is valid: %v", err)
	}
}

func insertSamples(t *testing.T, machine string, start time.Time, every time.Duration, n int, rate float64) {
	t.Helper()
	for i := 0; i < n; i++ {
		mustExecTest(t, testPool, `INSERT INTO metric_history (machine_id, timestamp, temperature, load, output, vibration, power_consumption)
			VALUES ($1, $2, 60, 50, $3, 1, 20)`, machine, start.Add(time.Duration(i)*every), rate)
	}
}

// The bug behind the free fix: totals must not depend on how many samples
// were taken.
func TestGenerateReport_OutputDoesNotDependOnSampleDensity(t *testing.T) {
	requireTestDB(t)
	seedOEEMachine(t, "m1", "ЧПУ-01", 40)
	seedOEEMachine(t, "m2", "ЧПУ-02", 40)
	day := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC)
	insertSamples(t, "m1", day, 4*time.Hour, 6, 30)     // 6 samples
	insertSamples(t, "m2", day, 4*time.Minute, 360, 30) // 360 samples, same 30/h rate
	store := NewStore(testPool)

	rep, err := store.GenerateReport(ReportParams{DateFrom: day, DateTo: day.Add(24 * time.Hour), GroupBy: "day"}, day.Add(48*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.MachineBreakdown) != 2 {
		t.Fatalf("breakdown = %d machines", len(rep.MachineBreakdown))
	}
	for _, r := range rep.MachineBreakdown {
		if r.TotalOutput != 720 { // 30 parts/h × 24 h
			t.Errorf("%s output = %v, want 720 regardless of sampling", r.MachineName, r.TotalOutput)
		}
	}
	if rep.Summary.TotalOutput != 1440 {
		t.Errorf("summary = %v, want 1440", rep.Summary.TotalOutput)
	}
}

func TestGenerateReport_CountsOngoingAndStraddlingDowntimes(t *testing.T) {
	requireTestDB(t)
	seedOEEMachine(t, "m1", "ЧПУ-01", 40)
	day := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC)
	now := day.Add(12 * time.Hour)
	insertSamples(t, "m1", day, time.Hour, 12, 24)
	// Started the day before and ended 02:00 — only 2 h fall in the window.
	mustExecTest(t, testPool, `INSERT INTO downtimes (id, machine_id, start_time, end_time, duration, reason)
		VALUES ('d-old', 'm1', $1, $2, 480, 'x')`, day.Add(-6*time.Hour), day.Add(2*time.Hour))
	// Still open since 10:00; "now" is 12:00 → 2 h.
	mustExecTest(t, testPool, `INSERT INTO downtimes (id, machine_id, start_time, end_time, duration, reason)
		VALUES ('d-open', 'm1', $1, NULL, NULL, 'x')`, day.Add(10*time.Hour))

	rep, err := NewStore(testPool).GenerateReport(ReportParams{DateFrom: day, DateTo: day.Add(24 * time.Hour), GroupBy: "day"}, now)
	if err != nil {
		t.Fatal(err)
	}
	row := rep.MachineBreakdown[0]
	if row.DowntimeHours != 4 {
		t.Errorf("downtime = %vh, want 4 (2 h straddling midnight + 2 h still open)", row.DowntimeHours)
	}
	// Window is clipped to "now" (12 h), so 4 h down of 12 → 66.7%, and
	// output = 24/h × 8 running hours.
	if math.Abs(row.UptimePercent-66.7) > 0.05 {
		t.Errorf("uptime = %v, want 66.7 (the 12 hours that haven't happened aren't counted)", row.UptimePercent)
	}
	if row.TotalOutput != 192 {
		t.Errorf("output = %v, want 192", row.TotalOutput)
	}
}

func TestGenerateReport_TimeSeriesHasNoFutureOrTrailingEmptyBucket(t *testing.T) {
	requireTestDB(t)
	seedOEEMachine(t, "m1", "ЧПУ-01", 40)
	start := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC)
	insertSamples(t, "m1", start, time.Hour, 72, 10) // three full days

	rep, err := NewStore(testPool).GenerateReport(
		ReportParams{DateFrom: start, DateTo: start.Add(3 * 24 * time.Hour), GroupBy: "day"}, start.Add(10*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.TimeSeries) != 3 {
		t.Fatalf("points = %d, want exactly 3 days (no empty 4th bucket)", len(rep.TimeSeries))
	}
	for i, p := range rep.TimeSeries {
		if p.Output != 240 {
			t.Errorf("day %d output = %v, want 240 (10/h × 24 h)", i, p.Output)
		}
	}

	// Mid-window "now": the future days must not appear.
	rep, _ = NewStore(testPool).GenerateReport(
		ReportParams{DateFrom: start, DateTo: start.Add(3 * 24 * time.Hour), GroupBy: "day"}, start.Add(30*time.Hour))
	if len(rep.TimeSeries) != 2 {
		t.Errorf("points = %d, want 2 (day 1 and the part-elapsed day 2)", len(rep.TimeSeries))
	}
}

// The three views of the same period must tell the same story.
func TestReportShiftsAndOEEAgreeOnProducedParts(t *testing.T) {
	requireTestDB(t)
	seedOEEMachine(t, "m1", "ЧПУ-01", 40)
	seedOEEMachine(t, "m2", "ЧПУ-02", 40)
	msk, _ := time.LoadLocation("Europe/Moscow")
	d1 := time.Date(2026, 10, 5, 0, 0, 0, 0, msk)
	d2 := d1.AddDate(0, 0, 1)
	now := d2.AddDate(0, 0, 1)
	for i, m := range []string{"m1", "m2"} {
		insertSamples(t, m, d1, 20*time.Minute, 144, float64(20+10*i))
	}
	mustExecTest(t, testPool, `INSERT INTO downtimes (id, machine_id, start_time, end_time, duration, reason)
		VALUES ('d1', 'm1', $1, $2, 180, 'x')`, d1.Add(7*time.Hour), d1.Add(10*time.Hour)) // crosses the night/day boundary
	store := NewStore(testPool)
	machines, _ := store.Machines()

	rep, err := store.GenerateReport(ReportParams{DateFrom: d1, DateTo: now}, now)
	if err != nil {
		t.Fatal(err)
	}
	shifts, err := store.GenerateShiftReport(d1, d2, machines, msk, now)
	if err != nil {
		t.Fatal(err)
	}
	oee, err := store.GenerateOEEReport(d1, d2, machines, msk, now)
	if err != nil {
		t.Fatal(err)
	}

	var shiftTotal float64
	for _, s := range shifts.Shifts {
		shiftTotal += s.TotalOutput
	}
	if d := math.Abs(rep.Summary.TotalOutput - oee.Summary.ProducedParts); d > 1 {
		t.Errorf("report %v vs OEE %v differ", rep.Summary.TotalOutput, oee.Summary.ProducedParts)
	}
	// Shift rows are rounded individually, so allow a rounding margin.
	if d := math.Abs(shiftTotal - oee.Summary.ProducedParts); d > float64(len(shifts.Shifts)) {
		t.Errorf("shifts %v vs OEE %v differ", shiftTotal, oee.Summary.ProducedParts)
	}
	// And the number itself: m1 = 20/h × (48−3) h = 900, m2 = 30/h × 48 h = 1440.
	if oee.Summary.ProducedParts != 2340 {
		t.Errorf("produced = %v, want 2340", oee.Summary.ProducedParts)
	}
	if math.Abs(rep.Summary.TotalDowntime-3) > 0.05 {
		t.Errorf("downtime = %v, want 3 h", rep.Summary.TotalDowntime)
	}
}

func TestReportHandler_IncludesLastDayAndEchoesRequestedDates(t *testing.T) {
	requireTestDB(t)
	seedOEEMachine(t, "m1", "ЧПУ-01", 40)
	today := time.Now().UTC().Truncate(24 * time.Hour)
	from := today.AddDate(0, 0, -2)
	srv := NewServer(NewStore(testPool), NewAuthManager(testPool), NewHub())

	body := fmt.Sprintf(`{"dateFrom":%q,"dateTo":%q,"machineIds":[],"groupBy":"day"}`,
		from.Format(time.RFC3339), today.Format(time.RFC3339))
	req := withUser(httptest.NewRequest(http.MethodPost, "/api/reports", strings.NewReader(body)), &User{ID: "u2", Role: RoleManager})
	rec := httptest.NewRecorder()
	srv.handleReport(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var rep ReportData
	if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if !rep.Params.DateTo.Equal(today) || !rep.Params.DateFrom.Equal(from) {
		t.Errorf("params echoed as %v..%v, want the dates the client sent", rep.Params.DateFrom, rep.Params.DateTo)
	}
	if n := len(rep.TimeSeries); n < 3 {
		t.Errorf("time series has %d points, want the 3 picked days including today", n)
	}
}

func TestReportHandler_RejectsBadPeriods(t *testing.T) {
	requireTestDB(t)
	srv := NewServer(NewStore(testPool), NewAuthManager(testPool), NewHub())
	for name, body := range map[string]string{
		"reversed":   `{"dateFrom":"2026-10-10T00:00:00Z","dateTo":"2026-10-01T00:00:00Z"}`,
		"too long":   `{"dateFrom":"2020-01-01T00:00:00Z","dateTo":"2026-10-01T00:00:00Z"}`,
		"no dates":   `{"machineIds":[]}`,
		"not a body": `nope`,
	} {
		req := withUser(httptest.NewRequest(http.MethodPost, "/api/reports", strings.NewReader(body)), &User{ID: "u2", Role: RoleManager})
		rec := httptest.NewRecorder()
		srv.handleReport(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", name, rec.Code)
		}
	}
}

// Rates that differ between shifts, with the downtime sitting in one shift:
// averaging over the whole day would give a different (wrong) answer than
// per-shift, so this pins that every screen uses the same unit.
func TestReportShiftsAndOEEAgreeExactlyWhenRateVariesByShift(t *testing.T) {
	requireTestDB(t)
	seedOEEMachine(t, "m1", "ЧПУ-01", 50)
	seedOEEMachine(t, "m2", "ЧПУ-02", 50)
	msk, _ := time.LoadLocation("Europe/Moscow")
	d1 := time.Date(2026, 10, 5, 0, 0, 0, 0, msk)
	d2 := d1.AddDate(0, 0, 1)
	now := d2.AddDate(0, 0, 1)

	shiftRate := func(h int) float64 {
		switch {
		case h < 8:
			return 10
		case h < 16:
			return 40
		default:
			return 25
		}
	}
	for i := 0; i < 144; i++ { // 20-minute samples over two days
		ts := d1.Add(time.Duration(i) * 20 * time.Minute)
		mustExecTest(t, testPool, `INSERT INTO metric_history (machine_id, timestamp, temperature, load, output, vibration, power_consumption)
			VALUES ('m1', $1, 60, 50, $2, 1, 20), ('m2', $1, 60, 50, 30, 1, 20)`, ts, shiftRate(ts.In(msk).Hour()))
	}
	// m1 is down 08:00–12:00 on the first day, inside the day shift.
	mustExecTest(t, testPool, `INSERT INTO downtimes (id, machine_id, start_time, end_time, duration, reason)
		VALUES ('d1', 'm1', $1, $2, 240, 'x')`, d1.Add(8*time.Hour), d1.Add(12*time.Hour))

	store := NewStore(testPool)
	machines, _ := store.Machines()
	rep, err := store.GenerateReport(ReportParams{DateFrom: d1, DateTo: now, GroupBy: "day"}, now)
	if err != nil {
		t.Fatal(err)
	}
	oee, err := store.GenerateOEEReport(d1, d2, machines, msk, now)
	if err != nil {
		t.Fatal(err)
	}
	shifts, err := store.GenerateShiftReport(d1, d2, machines, msk, now)
	if err != nil {
		t.Fatal(err)
	}

	// By hand. m1 day 1: 10×8 + 40×4 + 25×8 = 440; day 2: 10×8 + 40×8 + 25×8 = 600.
	// m2: 30 × 48 = 1440. Total 2480. (Averaging m1's whole first day instead
	// would give 25 × 20 = 500, i.e. 2540 in total.)
	const want = 2480.0
	if rep.Summary.TotalOutput != want {
		t.Errorf("report total = %v, want %v", rep.Summary.TotalOutput, want)
	}
	if oee.Summary.ProducedParts != want {
		t.Errorf("OEE produced = %v, want %v", oee.Summary.ProducedParts, want)
	}
	var shiftTotal float64
	for _, s := range shifts.Shifts {
		shiftTotal += s.TotalOutput
	}
	if shiftTotal != want {
		t.Errorf("shift report total = %v, want %v", shiftTotal, want)
	}

	// The daily bars add up to the headline number too.
	if len(rep.TimeSeries) != 2 || rep.TimeSeries[0].Output != 1160 || rep.TimeSeries[1].Output != 1320 {
		t.Errorf("daily series = %+v, want 1160 and 1320", rep.TimeSeries)
	}
	var m1 MachineReportRow
	for _, r := range rep.MachineBreakdown {
		if r.MachineID == "m1" {
			m1 = r
		}
	}
	if m1.TotalOutput != 1040 {
		t.Errorf("m1 report = %v, want 1040", m1.TotalOutput)
	}
}

func TestGenerateReport_HourlyGroupingStillWorksAndIsBounded(t *testing.T) {
	requireTestDB(t)
	seedOEEMachine(t, "m1", "ЧПУ-01", 40)
	start := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC)
	insertSamples(t, "m1", start, 10*time.Minute, 144, 12)

	rep, err := NewStore(testPool).GenerateReport(
		ReportParams{DateFrom: start, DateTo: start.Add(24 * time.Hour), GroupBy: "hour"}, start.Add(48*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.TimeSeries) != 24 {
		t.Fatalf("hourly points = %d, want 24", len(rep.TimeSeries))
	}
	for i, p := range rep.TimeSeries {
		if p.Output != 12 {
			t.Errorf("hour %d output = %v, want 12 (12/h × 1 h)", i, p.Output)
		}
	}
}
