-- Every report/OEE/shift query reads metric samples through this view so
-- that history can later be rolled up (compacted) without touching them:
-- a raw row counts as one sample; a rolled-up row carries the sums and
-- count of the samples it replaced.
CREATE OR REPLACE VIEW metric_samples AS
SELECT machine_id, "timestamp", 1::bigint AS samples,
       output AS output_sum, temperature AS temp_sum, load AS load_sum
FROM metric_history;
