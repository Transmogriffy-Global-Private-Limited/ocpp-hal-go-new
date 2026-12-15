-- Evidence for a charger that answers RemoteStop with Accepted but keeps
-- charging. accepted_at/accepted_meter_wh are the first acceptance and never
-- change; watch_meter_wh is the meter at the latest acceptance, so a re-sent
-- stop is judged only on energy delivered after it was accepted again.
ALTER TABLE v1_stop_workflows
    ADD COLUMN IF NOT EXISTS accepted_at TIMESTAMPTZ NULL,
    ADD COLUMN IF NOT EXISTS accepted_meter_wh BIGINT NULL,
    ADD COLUMN IF NOT EXISTS watch_meter_wh BIGINT NULL,
    ADD COLUMN IF NOT EXISTS ignored_resends INTEGER NOT NULL DEFAULT 0 CHECK (ignored_resends >= 0),
    ADD COLUMN IF NOT EXISTS ignored_at TIMESTAMPTZ NULL;

CREATE INDEX IF NOT EXISTS idx_v1_stop_workflows_accepted_watch
ON v1_stop_workflows (updated_at)
WHERE state = 'OCPP_ACCEPTED' AND ignored_at IS NULL;
