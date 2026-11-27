package main

import (
	"context"
	"fmt"
	"time"
)

// loadShiftCells loads, for every machine, one oeeCell per shift window:
// planned minutes, downtime minutes, output samples and scrap. It is the
// single data source behind OEE and the period report, and its unit — one
// machine × one 8-hour shift — is the same unit the shift report computes
// from, so the three screens add up to the same totals. (Parts made =
// mean rate × running hours is granularity-dependent; computing it over
// different windows on different screens made the totals disagree by
// ~0.1%.)
func (s *Store) loadShiftCells(ctx context.Context, ids []string, windows []shiftWindow, loc *time.Location, now time.Time) (map[string][]oeeCell, error) {
	cells := make(map[string][]oeeCell, len(ids))
	for _, id := range ids {
		row := make([]oeeCell, len(windows))
		for i, w := range windows {
			row[i].windowMin = w.to.Sub(w.from).Minutes()
		}
		cells[id] = row
	}
	if len(windows) == 0 || len(ids) == 0 {
		return cells, nil
	}
	rangeFrom, rangeTo := windows[0].from, windows[len(windows)-1].to
	index := make(map[string]int, len(windows))
	for i, w := range windows {
		index[w.date+"/"+w.def.Key] = i
	}
	tz := loc.String()

	rows, err := s.pool.Query(ctx, `
		SELECT machine_id, ("timestamp" AT TIME ZONE $4)::date,
			floor(extract(hour FROM ("timestamp" AT TIME ZONE $4)) / 8)::int,
			COALESCE(SUM(output_sum), 0), COALESCE(SUM(samples), 0)::bigint
		FROM metric_samples
		WHERE machine_id = ANY($1) AND "timestamp" >= $2 AND "timestamp" < $3
		GROUP BY machine_id, 2, 3`, ids, rangeFrom, rangeTo, tz)
	if err != nil {
		return nil, fmt.Errorf("cells: metrics: %w", err)
	}
	for rows.Next() {
		var id string
		var day time.Time
		var idx int
		var sum float64
		var n int64
		if err := rows.Scan(&id, &day, &idx, &sum, &n); err != nil {
			rows.Close()
			return nil, fmt.Errorf("cells: scan metrics: %w", err)
		}
		if idx >= 0 && idx < len(shiftDefs) {
			if wi, ok := index[day.Format("2006-01-02")+"/"+shiftDefs[idx].Key]; ok {
				cells[id][wi].outSum, cells[id][wi].samples = sum, n
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cells: metrics rows: %w", err)
	}

	srows, err := s.pool.Query(ctx, `
		SELECT machine_id, (occurred_at AT TIME ZONE $4)::date,
			floor(extract(hour FROM (occurred_at AT TIME ZONE $4)) / 8)::int, COALESCE(SUM(count), 0)
		FROM scrap_records
		WHERE machine_id = ANY($1) AND occurred_at >= $2 AND occurred_at < $3
		GROUP BY machine_id, 2, 3`, ids, rangeFrom, rangeTo, tz)
	if err != nil {
		return nil, fmt.Errorf("cells: scrap: %w", err)
	}
	for srows.Next() {
		var id string
		var day time.Time
		var idx int
		var n int64
		if err := srows.Scan(&id, &day, &idx, &n); err != nil {
			srows.Close()
			return nil, fmt.Errorf("cells: scan scrap: %w", err)
		}
		if idx >= 0 && idx < len(shiftDefs) {
			if wi, ok := index[day.Format("2006-01-02")+"/"+shiftDefs[idx].Key]; ok {
				cells[id][wi].scrap = float64(n)
			}
		}
	}
	srows.Close()
	if err := srows.Err(); err != nil {
		return nil, fmt.Errorf("cells: scrap rows: %w", err)
	}

	downs, err := s.downtimesByMachine(ctx, ids, rangeFrom, rangeTo, now)
	if err != nil {
		return nil, fmt.Errorf("cells: %w", err)
	}
	for id, intervals := range downs {
		for wi, w := range windows {
			cells[id][wi].downMin = overlapMinutes(intervals, w.from, w.to)
		}
	}
	return cells, nil
}
