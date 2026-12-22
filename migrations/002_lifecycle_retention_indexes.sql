-- Documentation-only SQL mirror of SQLite.migrateLifecycleRetention in
-- internal/store/lifecycle_retention_sqlite.go (OpenSQLite applies schema
-- changes in-code).
--
-- Only if missing, as checked by the in-code migration.
ALTER TABLE agent_commands ADD COLUMN expired INTEGER NOT NULL DEFAULT 0;

-- Summary rollup for pruned provider_delete_result audit events so
-- ProviderDeleteSummary remains exact after retention sweeps.
CREATE TABLE IF NOT EXISTS provider_delete_summary (
  id INTEGER PRIMARY KEY CHECK(id = 1),
  reports INTEGER NOT NULL DEFAULT 0,
  failures INTEGER NOT NULL DEFAULT 0,
  measured INTEGER NOT NULL DEFAULT 0,
  duration_total_nanos INTEGER NOT NULL DEFAULT 0,
  first_observed_at TEXT,
  last_observed_at TEXT
);

-- Index AckCommand's 24h prune DELETE on acked_at.
CREATE INDEX IF NOT EXISTS idx_agent_commands_acked_at
  ON agent_commands(acked_at)
  WHERE acked_at IS NOT NULL;

-- Index ArchiveHost's non-deleted worker check by hostId without scanning deleted history.
CREATE INDEX IF NOT EXISTS idx_workers_host_non_deleted
  ON workers(json_extract(data, '$.hostId'))
  WHERE COALESCE(json_extract(data, '$.state'), '') != 'deleted'
    AND json_extract(data, '$.hostId') IS NOT NULL;

-- Index provider_delete_results retention sweeps by observation time.
CREATE INDEX IF NOT EXISTS idx_provider_delete_results_observed_at
  ON provider_delete_results(observed_at);
