package main

import (
	"context"
	"fmt"
	"math"
	"time"
)

// ── Reports ──────────────────────────────────────────────────────────
//
// Aggregated from metric_samples/error_log/downtimes for the requested
// window. Efficiency has no directly stored source, so it's derived as
// uptime minus a small penalty per error (0.5pp each, floored at 0) — a
// documented heuristic.
//
// OUTPUT: metric_history.output is a RATE (parts/hour at that instant),
// not a count of parts. Summing the samples — which this file used to do —
// scales the "total" with how often samples are taken (every 4 s live), so
// it overstated production by an order of magnitude. Produced parts are
// now average rate × running hours, the same definition OEE uses
// (producedParts), so the reports, the shift report and OEE agree.

// producedParts is the number of parts a machine made in a window: the mean
// rate over the samples taken while it ran × the hours it ran. Samples
// exist only while a machine runs, so their mean is the running rate.
func producedParts(outputSum float64, samples int64, windowMin, downMin float64) float64 {
	if samples <= 0 {
		return 0
	}
	running := windowMin - downMin
	if running < 0 {
		running = 0
	}
	return outputSum / float64(samples) * running / 60
}

// maxReportDays bounds POST /api/reports so one request can't ask for an
// unbounded number of buckets.
const maxReportDays = 366

// reportWindow turns the calendar dates the client picked (sent as UTC
// midnight of the chosen day) into an exact [from, to) window of whole
// plant-timezone days, so the report, the shift report and OEE cut days at
// the same instants and the last picked day is included. The previous
// behaviour used the raw instants, which dropped the entire last day.
func reportWindow(dateFrom, dateTo time.Time, loc *time.Location) (from, to time.Time, err error) {
	if dateFrom.IsZero() || dateTo.IsZero() {
		return from, to, fmt.Errorf("dateFrom and dateTo are required")
	}
	f, t := dateFrom.UTC(), dateTo.UTC()
	from = time.Date(f.Year(), f.Month(), f.Day(), 0, 0, 0, 0, loc)
	to = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, loc)
	if !to.After(from) {
		return from, to, fmt.Errorf("dateTo is before dateFrom")
	}
	if to.Sub(from) > maxReportDays*24*time.Hour {
		return from, to, fmt.Errorf("range is longer than %d days", maxReportDays)
	}
	return from, to, nil
}

// dayStart returns midnight of t's calendar day in t's own location.
func dayStart(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}

// GenerateReport builds the period report for p.DateFrom..p.DateTo, which
// must be a window of whole days in one location (see reportWindow). Per
// machine totals come from the same per-shift cells OEE uses, so the two
// screens agree.
func (s *Store) GenerateReport(p ReportParams, now time.Time) (ReportData, error) {
	ctx := context.Background()
	machines, err := s.Machines()
	if err != nil {
		return ReportData{}, fmt.Errorf("report: %w", err)
	}
	filtered := make([]*Machine, 0)
	for _, m := range machines {
		if len(p.MachineIDs) == 0 || contains(p.MachineIDs, m.ID) {
			filtered = append(filtered, m)
		}
	}
	ids := make([]string, len(filtered))
	for i, m := range filtered {
		ids[i] = m.ID
	}

	// Don't count time that hasn't happened yet.
	windowEnd := p.DateTo
	if windowEnd.After(now) {
		windowEnd = now
	}
	loc := p.DateFrom.Location()
	windows := shiftWindows(dayStart(p.DateFrom), dayStart(p.DateTo.Add(-time.Nanosecond)), loc, now)

	cells, err := s.loadShiftCells(ctx, ids, windows, loc, now)
	if err != nil {
		return ReportData{}, fmt.Errorf("report: %w", err)
	}
	errCounts, err := s.machineErrorCounts(ctx, ids, p.DateFrom, windowEnd)
	if err != nil {
		return ReportData{}, fmt.Errorf("report: %w", err)
	}

	breakdown := make([]MachineReportRow, 0, len(filtered))
	var totalProduced, sumUptime, totalDownMin, sumEff float64
	var totalErrors int
	for _, m := range filtered {
		var windowMin, down, produced float64
		for _, c := range cells[m.ID] {
			a := c.acc(m.RatedOutput)
			windowMin += a.windowMin
			down += a.downMin
			produced += a.producedPt
		}

		uptimePercent := 100.0
		if windowMin > 0 {
			uptimePercent = clamp(100*(1-down/windowMin), 0, 100)
		}
		errs := errCounts[m.ID]
		efficiency := clamp(uptimePercent-float64(errs)*0.5, 0, 100)

		breakdown = append(breakdown, MachineReportRow{
			MachineID:     m.ID,
			MachineName:   m.Name,
			TotalOutput:   math.Round(produced),
			UptimePercent: round1(uptimePercent),
			DowntimeHours: round1(down / 60),
			ErrorCount:    errs,
			Efficiency:    round1(efficiency),
		})
		totalProduced += produced
		sumUptime += round1(uptimePercent)
		totalDownMin += down
		totalErrors += errs
		sumEff += round1(efficiency)
	}

	timeSeries, err := s.buildTimeSeries(ctx, p, windowEnd, ids, windows, cells, now)
	if err != nil {
		return ReportData{}, fmt.Errorf("report: %w", err)
	}

	n := float64(len(breakdown))
	if n == 0 {
		n = 1
	}
	return ReportData{
		GeneratedAt: now,
		Params:      p,
		Summary: ReportSummary{
			TotalOutput:   math.Round(totalProduced),
			AvgUptime:     round1(sumUptime / n),
			TotalDowntime: round1(totalDownMin / 60),
			TotalErrors:   totalErrors,
			Efficiency:    round1(sumEff / n),
		},
		TimeSeries:       timeSeries,
		MachineBreakdown: breakdown,
	}, nil
}

func (s *Store) machineErrorCounts(ctx context.Context, ids []string, from, to time.Time) (map[string]int, error) {
	out := make(map[string]int, len(ids))
	if len(ids) == 0 || !to.After(from) {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT machine_id, COUNT(*) FROM error_log
		WHERE machine_id = ANY($1) AND "timestamp" >= $2 AND "timestamp" < $3
		GROUP BY machine_id`, ids, from, to)
	if err != nil {
		return nil, fmt.Errorf("query error counts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, fmt.Errorf("scan error counts: %w", err)
		}
		out[id] = n
	}
	return out, rows.Err()
}

type downtimeInterval struct {
	start, end time.Time
}

// downtimesByMachine returns, per machine, every downtime overlapping
// [from, to). A downtime that is still open counts as lasting until now —
// the old per-machine totals summed only closed rows that *started* inside
// the window, so an ongoing stop was invisible and a stop that began the
// day before was missed.
func (s *Store) downtimesByMachine(ctx context.Context, ids []string, from, to, now time.Time) (map[string][]downtimeInterval, error) {
	out := make(map[string][]downtimeInterval, len(ids))
	if len(ids) == 0 || !to.After(from) {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT machine_id, start_time, end_time FROM downtimes
		WHERE machine_id = ANY($1) AND start_time < $3 AND (end_time IS NULL OR end_time > $2)`,
		ids, from, to)
	if err != nil {
		return nil, fmt.Errorf("query downtimes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var start time.Time
		var end *time.Time
		if err := rows.Scan(&id, &start, &end); err != nil {
			return nil, fmt.Errorf("scan downtimes: %w", err)
		}
		e := now
		if end != nil {
			e = *end
		}
		out[id] = append(out[id], downtimeInterval{start: start, end: e})
	}
	return out, rows.Err()
}

type bucketKey struct {
	machine string
	bucket  int64
}

type bucketSums struct {
	outputSum, tempSum, loadSum float64
	samples                     int64
}

// buildTimeSeries buckets the window into p.GroupBy-sized steps starting at
// p.DateFrom (not calendar-aligned for week/month); future buckets are not
// emitted. For steps of a shift or longer the output is assembled from the
// same per-shift cells as the totals, so the bars add up to the headline
// number. Hourly steps are finer than a cell, so they fall back to a direct
// per-hour calculation.
func (s *Store) buildTimeSeries(ctx context.Context, p ReportParams, windowEnd time.Time, ids []string, windows []shiftWindow, cells map[string][]oeeCell, now time.Time) ([]TimeSeriesPoint, error) {
	step := stepDuration(p.GroupBy)
	points := make([]TimeSeriesPoint, 0)
	if len(ids) == 0 || !windowEnd.After(p.DateFrom) {
		return points, nil
	}
	errCounts, err := s.bucketErrorCounts(ctx, ids, p.DateFrom, windowEnd, step)
	if err != nil {
		return nil, err
	}
	loadSums, err := s.bucketMetricSums(ctx, ids, p.DateFrom, windowEnd, step)
	if err != nil {
		return nil, err
	}

	// Per-hour path: needs per-machine rate sums and downtime intervals.
	var downs map[string][]downtimeInterval
	if step < shiftHours*time.Hour {
		if downs, err = s.downtimesByMachine(ctx, ids, p.DateFrom, windowEnd, now); err != nil {
			return nil, err
		}
	}

	for i, t := int64(0), p.DateFrom; t.Before(windowEnd); i, t = i+1, t.Add(step) {
		bEnd := t.Add(step)
		if bEnd.After(windowEnd) {
			bEnd = windowEnd
		}
		bMin := bEnd.Sub(t).Minutes()

		var output, downTotal, fleetMin float64
		if downs == nil {
			for _, id := range ids {
				for wi, w := range windows {
					if w.from.Before(t) || !w.from.Before(bEnd) {
						continue
					}
					a := cells[id][wi].acc(0)
					output += a.producedPt
					downTotal += a.downMin
					fleetMin += a.windowMin
				}
			}
		} else {
			fleetMin = bMin * float64(len(ids))
			for _, id := range ids {
				down := math.Min(overlapMinutes(downs[id], t, bEnd), bMin)
				downTotal += down
				if b, ok := loadSums.perMachine[bucketKey{id, i}]; ok {
					output += producedParts(b.outputSum, b.samples, bMin, down)
				}
			}
		}

		uptime := 100.0
		if fleetMin > 0 {
			uptime = clamp(100*(1-downTotal/fleetMin), 0, 100)
		}
		var avgTemp, avgLoad float64
		if b := loadSums.total[i]; b.samples > 0 {
			avgTemp, avgLoad = b.tempSum/float64(b.samples), b.loadSum/float64(b.samples)
		}
		points = append(points, TimeSeriesPoint{
			Timestamp:      t,
			Output:         math.Round(output),
			Uptime:         round1(uptime),
			AvgTemperature: round1(avgTemp),
			AvgLoad:        round1(avgLoad),
			ErrorCount:     errCounts[i],
		})
	}
	return points, nil
}

type bucketMetricSums struct {
	perMachine map[bucketKey]bucketSums
	total      map[int64]bucketSums
}

func (s *Store) bucketMetricSums(ctx context.Context, ids []string, from, to time.Time, step time.Duration) (bucketMetricSums, error) {
	out := bucketMetricSums{perMachine: make(map[bucketKey]bucketSums), total: make(map[int64]bucketSums)}
	rows, err := s.pool.Query(ctx, `
		SELECT machine_id, floor(extract(epoch FROM ("timestamp" - $2)) / $4)::bigint,
			COALESCE(SUM(output_sum), 0), COALESCE(SUM(temp_sum), 0), COALESCE(SUM(load_sum), 0),
			COALESCE(SUM(samples), 0)::bigint
		FROM metric_samples
		WHERE machine_id = ANY($1) AND "timestamp" >= $2 AND "timestamp" < $3
		GROUP BY machine_id, 2`, ids, from, to, step.Seconds())
	if err != nil {
		return out, fmt.Errorf("query bucket sums: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var k bucketKey
		var b bucketSums
		if err := rows.Scan(&k.machine, &k.bucket, &b.outputSum, &b.tempSum, &b.loadSum, &b.samples); err != nil {
			return out, fmt.Errorf("scan bucket sums: %w", err)
		}
		out.perMachine[k] = b
		t := out.total[k.bucket]
		t.outputSum += b.outputSum
		t.tempSum += b.tempSum
		t.loadSum += b.loadSum
		t.samples += b.samples
		out.total[k.bucket] = t
	}
	return out, rows.Err()
}

func (s *Store) bucketErrorCounts(ctx context.Context, ids []string, from, to time.Time, step time.Duration) (map[int64]int, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT floor(extract(epoch FROM ("timestamp" - $2)) / $4)::bigint, COUNT(*)
		FROM error_log
		WHERE machine_id = ANY($1) AND "timestamp" >= $2 AND "timestamp" < $3
		GROUP BY 1`, ids, from, to, step.Seconds())
	if err != nil {
		return nil, fmt.Errorf("query bucket errors: %w", err)
	}
	defer rows.Close()
	out := make(map[int64]int)
	for rows.Next() {
		var bucket int64
		var n int
		if err := rows.Scan(&bucket, &n); err != nil {
			return nil, fmt.Errorf("scan bucket errors: %w", err)
		}
		out[bucket] = n
	}
	return out, rows.Err()
}
