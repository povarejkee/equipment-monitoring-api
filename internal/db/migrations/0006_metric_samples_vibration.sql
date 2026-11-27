-- Anomaly detection baselines vibration too, so the sample view must carry it.
-- (A view can only gain columns at the end — existing readers are unaffected.)
CREATE OR REPLACE VIEW metric_samples AS
SELECT machine_id, "timestamp", 1::bigint AS samples,
       output AS output_sum, temperature AS temp_sum, load AS load_sum,
       vibration AS vib_sum
FROM metric_history;
