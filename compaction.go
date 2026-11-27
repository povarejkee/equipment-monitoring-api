package main

import (
	"context"
	"fmt"
	"math"
	"time"
)

// ── history compaction ───────────────────────────────────────────────

const (
	// rawRetention is how long full-resolution samples are kept before
	// being folded into 5-minute buckets.
	rawRetention = 48 * time.Hour
	// rollupBucket is the compacted resolution.
	rollupBucket = 5 * time.Minute
	// rollupRetention bounds the compacted table (a little over the longest
	// report range, maxReportDays).
	rollupRetention = 400 * 24 * time.Hour
	// compactSlice is how much history one statement compacts, so a first
	// run over weeks of backlog is a series of small transactions rather
	// than one enormous one.
	compactSlice = 6 * time.Hour
	// compactionEvery is how often the background loop runs.
	compactionEvery = time.Hour
)

// CompactMetricHistory folds raw samples older than rawRetention into
// 5-minute buckets and returns how many raw rows it replaced.
//
// Each slice is a single statement — DELETE ... RETURNING feeding an
// INSERT ... ON CONFLICT — so a row is never counted twice or lost: it is
// either still raw or already in a bucket. A bucket that straddles the
// cutoff is completed on a later run (ON CONFLICT adds to it), and readers
// (the metric_samples view) see raw and compacted rows together, so
// nothing double-counts in between. Safe to run concurrently with itself
// and with Tick().
func (s *Store) CompactMetricHistory(ctx context.Context) (int64, error) {
	cutoff := time.Now().Add(-rawRetention).Truncate(rollupBucket)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		var oldest *time.Time
		if err := s.pool.QueryRow(ctx,
			`SELECT min("timestamp") FROM metric_history WHERE "timestamp" < $1`, cutoff).Scan(&oldest); err != nil {
			return total, fmt.Errorf("compact: find oldest: %w", err)
		}
		if oldest == nil {
			return total, nil
		}
		sliceEnd := oldest.Truncate(rollupBucket).Add(compactSlice)
		if sliceEnd.After(cutoff) {
			sliceEnd = cutoff
		}

		var moved int64
		err := s.pool.QueryRow(ctx, `
			WITH moved AS (
				DELETE FROM metric_history WHERE "timestamp" < $1
				RETURNING machine_id, "timestamp", output, temperature, load, vibration, power_consumption
			), folded AS (
				INSERT INTO metric_history_5m (machine_id, bucket_start, samples, output_sum, temp_sum, load_sum, vib_sum, power_sum)
				SELECT machine_id,
					to_timestamp(floor(extract(epoch FROM "timestamp") / $2) * $2),
					COUNT(*), SUM(output), SUM(temperature), SUM(load), SUM(vibration), SUM(power_consumption)
				FROM moved
				GROUP BY machine_id, 2
				ON CONFLICT (machine_id, bucket_start) DO UPDATE SET
					samples    = metric_history_5m.samples    + EXCLUDED.samples,
					output_sum = metric_history_5m.output_sum + EXCLUDED.output_sum,
					temp_sum   = metric_history_5m.temp_sum   + EXCLUDED.temp_sum,
					load_sum   = metric_history_5m.load_sum   + EXCLUDED.load_sum,
					vib_sum    = metric_history_5m.vib_sum    + EXCLUDED.vib_sum,
					power_sum  = metric_history_5m.power_sum  + EXCLUDED.power_sum
				RETURNING 1
			)
			SELECT COUNT(*) FROM moved`, sliceEnd, rollupBucket.Seconds()).Scan(&moved)
		if err != nil {
			return total, fmt.Errorf("compact: fold slice ending %s: %w", sliceEnd.Format(time.RFC3339), err)
		}
		total += moved
		if moved == 0 {
			return total, nil // nothing left below the cutoff (guards against a spin)
		}
	}
}

// RunCompactionLoop compacts now and then every compactionEvery until ctx
// ends.
func (s *Store) RunCompactionLoop(ctx context.Context) {
	run := func() {
		cctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		n, err := s.CompactMetricHistory(cctx)
		switch {
		case err != nil && ctx.Err() == nil:
			logger.Error("compact metric history failed", "error", err, "rowsCompactedBeforeError", n)
		case n > 0:
			logger.Info("compacted metric history", "rows", n)
		}
	}
	run()
	ticker := time.NewTicker(compactionEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}

// ── history for the machine chart ────────────────────────────────────

// maxHistoryHours is the longest range History serves (the rollup
// retention); it also keeps hours*time.Hour from overflowing.
const maxHistoryHours = int(rollupRetention / time.Hour)

const historyTargetPoints = 720

// historyStep picks the bucket width (seconds) so a range returns about
// historyTargetPoints points: multiples of 4 s (the live tick) below a
// minute, of a minute below 5 minutes and of 5 minutes beyond — so a
// compacted 5-minute bucket is never split across two chart points.
func historyStep(hours int) int {
	raw := int(math.Ceil(float64(hours) * 3600 / historyTargetPoints))
	switch {
	case raw < 60:
		return roundUp(maxInt(raw, 4), 4)
	case raw < 300:
		return roundUp(raw, 60)
	default:
		return roundUp(raw, 300)
	}
}

func roundUp(v, multiple int) int { return (v + multiple - 1) / multiple * multiple }

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
