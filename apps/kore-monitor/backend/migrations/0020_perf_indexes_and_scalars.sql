-- Performance indexes and scalar readings, migration 20.
--
-- The telemetry read paths (history windows, the hourly rollup, the raw
-- prune) used to extract cpu/ram/gpu/vram from the stored JSON payload. A
-- payload holds the full Docker inventory and runs to 15-64 KB, so every
-- reading read overflow pages to get four numbers. New rows now carry the
-- four percentages as columns (NULL for a metric the sample did not
-- report); the read paths fall back to JSON only for rows written before
-- this migration.
--
-- `metrics_raw_scalar_idx` covers the history query exactly: filter by
-- monitor and time range, order by time/id, and carry the four scalars so
-- the row lookup never touches the payload.
--
-- `heartbeats_monitor_time_status_idx` replaces the old (monitor_id, time)
-- index with the same columns plus id and status. The strip aggregate and
-- the latest-beat lookup stay inside the index; `heartbeats_time_idx` was
-- never used by a query plan once this exists (retention now probes the
-- per-monitor index through EXISTS).
--
-- `metrics_raw_time_idx` gains id and monitor_id: the rollup pages raw rows
-- in (time, id) order, and the time-leading index is what makes that
-- keyset walk an index scan instead of a sort.
--
-- A backup agent credential hash is unique by construction; the partial
-- unique index makes the lookup a single probe and enforces it.

ALTER TABLE metrics_raw ADD COLUMN cpu REAL;
ALTER TABLE metrics_raw ADD COLUMN ram REAL;
ALTER TABLE metrics_raw ADD COLUMN gpu REAL;
ALTER TABLE metrics_raw ADD COLUMN vram REAL;

CREATE INDEX IF NOT EXISTS metrics_raw_scalar_idx
    ON metrics_raw (monitor_id, time DESC, id DESC, cpu, ram, gpu, vram);

DROP INDEX IF EXISTS heartbeats_monitor_time_idx;
DROP INDEX IF EXISTS heartbeats_time_idx;
CREATE INDEX IF NOT EXISTS heartbeats_monitor_time_status_idx
    ON heartbeats (monitor_id, time DESC, id DESC, status);

DROP INDEX IF EXISTS metrics_raw_time_idx;
CREATE INDEX IF NOT EXISTS metrics_raw_time_idx
    ON metrics_raw (time, id, monitor_id);

CREATE UNIQUE INDEX IF NOT EXISTS backup_agents_token_hash_idx
    ON backup_agents (token_hash)
    WHERE token_hash IS NOT NULL;
