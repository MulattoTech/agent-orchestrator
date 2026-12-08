-- +goose Up
CREATE INDEX idx_reports_project_schedule ON reports(project_id, delivery_state, available_at, created_at, id);
CREATE INDEX idx_reports_pending_done_batch ON reports(project_id, delivery_batch_id) WHERE delivery_state = 'pending' AND state = 'done';

-- +goose Down
DROP INDEX IF EXISTS idx_reports_pending_done_batch;
DROP INDEX IF EXISTS idx_reports_project_schedule;
