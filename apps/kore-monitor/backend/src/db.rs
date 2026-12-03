use std::path::Path;
use std::time::Duration;

use anyhow::Context;
use sqlx::SqlitePool;
use sqlx::sqlite::{SqliteConnectOptions, SqliteJournalMode, SqlitePoolOptions, SqliteSynchronous};

/// Upper bound the WAL file is truncated back to after a checkpoint, in
/// bytes. Without it the `-wal` file stays at its peak size forever (a large
/// delete or an import leaves hundreds of MB behind).
pub const JOURNAL_SIZE_LIMIT_BYTES: i64 = 64 * 1024 * 1024;
/// Page cache per connection, in KiB (negative means KiB rather than pages).
const CACHE_SIZE_KIB: i64 = 16 * 1024;
/// Memory-mapped region for reading the database file, in bytes. WAL is not
/// mapped; this only removes copies for the main file's index and table
/// pages, which the read-heavy history and strip queries touch most.
const MMAP_SIZE_BYTES: i64 = 128 * 1024 * 1024;
/// Pool connections. SQLite allows one writer, but reads run concurrently
/// with a writer in WAL: `/healthz`, SSE revalidation and 1 Hz pushes must
/// not queue behind long strip or cold uptime reads. The previous five left
/// no headroom for exactly that mix.
const MAX_CONNECTIONS: u32 = 10;

/// Open (creating when missing) the SQLite database and run migrations.
///
/// WAL mode and a busy timeout: the importer may run against a copy while
/// the live database keeps serving, and short write bursts must not fail.
///
/// `synchronous = NORMAL` is the documented safe setting for WAL: a commit
/// is durable once the WAL is synced at checkpoint, and a power loss can at
/// worst roll back the last few commits — never corrupt the database. FULL
/// fsyncs on every commit, which at 1 Hz telemetry from a fleet is most of
/// the write path's cost and lengthens every write-lock hold.
///
/// Temporary tables (the grouped strip and rollup aggregates) stay in
/// memory instead of spilling to disk, and the bounded page cache plus
/// mmap keep index walks off the fsync-heavy path.
/// The database file in `data_dir`: `koremonitor.db`, or the `flatline.db`
/// an install from before the rename already has (never both: an existing
/// old file is kept in place, not renamed under a running backup job).
pub fn database_path(data_dir: &Path) -> std::path::PathBuf {
    let current = data_dir.join("koremonitor.db");
    let old = data_dir.join("flatline.db");
    if !current.exists() && old.exists() {
        old
    } else {
        current
    }
}

pub async fn connect(data_dir: &Path) -> anyhow::Result<SqlitePool> {
    std::fs::create_dir_all(data_dir)
        .with_context(|| format!("create data dir {}", data_dir.display()))?;

    let options = SqliteConnectOptions::new()
        .filename(database_path(data_dir))
        .create_if_missing(true)
        .journal_mode(SqliteJournalMode::Wal)
        .foreign_keys(true)
        .synchronous(SqliteSynchronous::Normal)
        .pragma("journal_size_limit", JOURNAL_SIZE_LIMIT_BYTES.to_string())
        .pragma("temp_store", "MEMORY")
        .pragma("cache_size", (-CACHE_SIZE_KIB).to_string())
        .pragma("mmap_size", MMAP_SIZE_BYTES.to_string())
        .busy_timeout(Duration::from_secs(5));

    let pool = SqlitePoolOptions::new()
        .max_connections(MAX_CONNECTIONS)
        .connect_with(options)
        .await
        .context("open sqlite database")?;

    sqlx::migrate!("./migrations")
        .run(&pool)
        .await
        .context("run migrations")?;

    // Record the query plans the first requests are about to need, and apply
    // the same indexes this process will keep using. `0x10002` asks for
    // indexes only (no table stats), which is what SQLite recommends after
    // schema changes; a failure here is not fatal — the next daily pass
    // retries.
    if let Err(error) = sqlx::query("PRAGMA optimize=0x10002").execute(&pool).await {
        tracing::warn!("sqlite: initial PRAGMA optimize failed: {error}");
    }

    Ok(pool)
}

/// Refresh SQLite's planner statistics after a maintenance pass.
///
/// `PRAGMA optimize` without flags runs the analyses the query planner has
/// asked for and is cheap enough for the daily job; it keeps index choices
/// sound as tables grow and shrink (prunes, imports, deletions).
pub async fn optimize(pool: &SqlitePool) {
    if let Err(error) = sqlx::query("PRAGMA optimize").execute(pool).await {
        tracing::warn!("sqlite: PRAGMA optimize failed: {error}");
    }
}

/// Rows deleted per statement when clearing a monitor's history.
pub const DELETE_BATCH: i64 = 2000;
/// Pause between delete batches, so waiting writers get the lock.
const DELETE_BATCH_PAUSE: Duration = Duration::from_millis(5);

/// Delete a monitor's telemetry and heartbeats in bounded batches.
///
/// Called before the monitor row itself is deleted: the `ON DELETE CASCADE`
/// alone removed ~86k raw and ~17k hourly rows per monitor (more for a
/// group) in one statement, holding the write lock for the whole cascade.
/// Each batch here is its own short transaction on a `monitor_id` index.
/// Rows written while this runs are left to the final cascade, which then
/// only has seconds of data to remove. Returns the rows deleted.
pub async fn delete_monitor_history(pool: &SqlitePool, monitor_id: i64) -> sqlx::Result<u64> {
    let mut deleted = 0;
    for table in [
        "metrics_raw",
        "metrics_hourly",
        "metrics_rollup_dirty",
        "heartbeats",
    ] {
        // Dynamic only in an internal constant table name; never user input.
        let sql = format!(
            "DELETE FROM {table} WHERE id IN (SELECT id FROM {table} WHERE monitor_id = ? LIMIT ?)"
        );
        loop {
            let result = sqlx::query(sqlx::AssertSqlSafe(sql.clone()))
                .bind(monitor_id)
                .bind(DELETE_BATCH)
                .execute(pool)
                .await?;
            deleted += result.rows_affected();
            if (result.rows_affected() as i64) < DELETE_BATCH {
                break;
            }
            tokio::time::sleep(DELETE_BATCH_PAUSE).await;
        }
    }
    Ok(deleted)
}

#[cfg(test)]
mod path_tests {
    use super::database_path;

    #[test]
    fn a_new_install_uses_koremonitor_db_and_an_old_one_keeps_its_file() {
        let fresh = tempfile::tempdir().unwrap();
        assert_eq!(
            database_path(fresh.path()),
            fresh.path().join("koremonitor.db")
        );

        let old = tempfile::tempdir().unwrap();
        std::fs::write(old.path().join("flatline.db"), b"").unwrap();
        assert_eq!(database_path(old.path()), old.path().join("flatline.db"));

        // Once the new file exists it wins.
        std::fs::write(old.path().join("koremonitor.db"), b"").unwrap();
        assert_eq!(database_path(old.path()), old.path().join("koremonitor.db"));
    }
}
