ALTER TABLE task_report.tasks
  ADD COLUMN IF NOT EXISTS import_rows_registered boolean NOT NULL DEFAULT false;

UPDATE task_report.tasks SET import_rows_registered=true WHERE import_total_rows>0;

-- Older workers registered all rows in one transaction, before counters existed.
WITH registered AS (
  SELECT r.task_id, count(*) AS total, count(r.committed_at) AS committed
  FROM task_report.import_rows r JOIN task_report.tasks t ON t.id=r.task_id
  WHERE t.kind='import' AND t.state IN ('pending','running','failed') AND NOT t.import_rows_registered
  GROUP BY r.task_id
)
UPDATE task_report.tasks t SET import_rows_registered=true,
  import_total_rows=r.total, import_committed_rows=r.committed
FROM registered r WHERE t.id=r.task_id;
