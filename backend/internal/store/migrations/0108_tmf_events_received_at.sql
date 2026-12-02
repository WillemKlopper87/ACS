-- When the ACS received each event, set by the server. event_time is what the
-- sender claims and may be any value, so fault ingestion walks received_at
-- instead: a sender cannot date events into the future to stay "newest" and
-- crowd real CPE faults out of alerting. Existing rows take the earlier of
-- their event time and now, so a row already dated in the future cannot
-- block the walk either.
ALTER TABLE tmf_events ADD COLUMN IF NOT EXISTS received_at TIMESTAMPTZ;
UPDATE tmf_events SET received_at = LEAST(event_time, now()) WHERE received_at IS NULL;
ALTER TABLE tmf_events ALTER COLUMN received_at SET DEFAULT now();
ALTER TABLE tmf_events ALTER COLUMN received_at SET NOT NULL;
CREATE INDEX IF NOT EXISTS tmf_events_fault_received_idx ON tmf_events (received_at, id) WHERE event_type = 'DeviceFault';
