-- Compacted metric history. Raw samples arrive every 4 seconds per machine
-- (~270k rows/day for 12 machines), which exhausts a 1 GB database in
-- weeks. Rows older than the raw-retention window are folded into 5-minute
-- buckets that keep the SUM and COUNT of what they replaced, so averages,
-- production totals and baselines computed from them are unchanged.
CREATE TABLE IF NOT EXISTS metric_history_5m (
    machine_id   TEXT NOT NULL REFERENCES machines (id) ON DELETE CASCADE,
    bucket_start TIMESTAMPTZ NOT NULL,
    samples      BIGINT NOT NULL CHECK (samples > 0),
    output_sum   DOUBLE PRECISION NOT NULL,
    temp_sum     DOUBLE PRECISION NOT NULL,
    load_sum     DOUBLE PRECISION NOT NULL,
    vib_sum      DOUBLE PRECISION NOT NULL,
    power_sum    DOUBLE PRECISION NOT NULL,
    PRIMARY KEY (machine_id, bucket_start)
);

-- Readers see raw and compacted rows as one stream of (weighted) samples.
-- Columns are only appended, so existing readers are unaffected.
CREATE OR REPLACE VIEW metric_samples AS
SELECT machine_id, "timestamp", 1::bigint AS samples,
       output AS output_sum, temperature AS temp_sum, load AS load_sum,
       vibration AS vib_sum, power_consumption AS power_sum
FROM metric_history
UNION ALL
SELECT machine_id, bucket_start AS "timestamp", samples,
       output_sum, temp_sum, load_sum, vib_sum, power_sum
FROM metric_history_5m;
