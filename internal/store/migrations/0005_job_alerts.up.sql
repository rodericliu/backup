-- Failed jobs are pushed to WeCom once (PRD W-5); alerted_at marks those
-- already sent or present when alerts were turned on.
ALTER TABLE jobs ADD COLUMN alerted_at timestamptz;
UPDATE jobs SET alerted_at = updated_at WHERE status = 'failed';
CREATE INDEX jobs_unalerted ON jobs (scheduled_at) WHERE status = 'failed' AND alerted_at IS NULL;
