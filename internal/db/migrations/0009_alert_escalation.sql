-- Escalation of critical alerts nobody has acknowledged: how many times it
-- has been re-sent and when last, so each re-send is claimed exactly once.
ALTER TABLE alerts ADD COLUMN IF NOT EXISTS escalation_count INTEGER NOT NULL DEFAULT 0;
ALTER TABLE alerts ADD COLUMN IF NOT EXISTS escalated_at TIMESTAMPTZ;
CREATE INDEX IF NOT EXISTS idx_alerts_open_critical ON alerts ("timestamp")
    WHERE severity = 'critical' AND NOT acknowledged;
