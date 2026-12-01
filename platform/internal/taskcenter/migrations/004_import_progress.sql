ALTER TABLE task_report.tasks
  ADD COLUMN IF NOT EXISTS import_total_rows bigint NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS import_committed_rows bigint NOT NULL DEFAULT 0;
