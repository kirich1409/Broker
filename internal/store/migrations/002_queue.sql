ALTER TABLE jobs RENAME TO jobs_v1;

CREATE TABLE jobs (
    sequence            INTEGER PRIMARY KEY AUTOINCREMENT,
    job_id              TEXT NOT NULL UNIQUE CHECK (length(job_id) > 0),
    task_id             TEXT CHECK (length(task_id) BETWEEN 1 AND 128),
    request_id          TEXT NOT NULL UNIQUE CHECK (length(request_id) BETWEEN 1 AND 128),
    request_digest      BLOB NOT NULL CHECK (length(request_digest) = 32),
    workload            TEXT NOT NULL CHECK (length(workload) > 0),
    pool                TEXT NOT NULL CHECK (length(pool) > 0),
    tool                TEXT NOT NULL CHECK (length(tool) > 0),
    root_path           TEXT,
    cwd                 TEXT NOT NULL CHECK (substr(cwd, 1, 1) = '/'),
    state               TEXT NOT NULL CHECK (state IN (
                            'queued', 'starting', 'running', 'publishing', 'succeeded', 'failed', 'interrupted', 'cancelled', 'timed_out'
                        )),
    root_key            TEXT,
    timeout_ns          INTEGER NOT NULL DEFAULT 3600000000000 CHECK (timeout_ns > 0),
    log_expires_at_ms   INTEGER,
    temperature         TEXT CHECK (temperature IN ('hot','cold')),
    reason              TEXT,
    accepted_at_ms      INTEGER NOT NULL,
    started_at_ms       INTEGER,
    finished_at_ms      INTEGER,
    released_at_ms      INTEGER,
    pid                 INTEGER CHECK (pid > 0),
    process_start_us    INTEGER CHECK (process_start_us > 0),
    pgid                INTEGER CHECK (pgid > 0),
    exit_code           INTEGER CHECK (exit_code BETWEEN 0 AND 255),
    term_signal         INTEGER CHECK (term_signal > 0),
    duration_ms         INTEGER CHECK (duration_ms >= 0),
    peak_rss_bytes      INTEGER CHECK (peak_rss_bytes >= 0),
    stdout_truncated    INTEGER NOT NULL DEFAULT 0 CHECK (stdout_truncated IN (0, 1)),
    stderr_truncated    INTEGER NOT NULL DEFAULT 0 CHECK (stderr_truncated IN (0, 1)),

    CHECK (root_path IS NULL OR substr(root_path, 1, 1) = '/'),
    CHECK (workload <> 'build' OR root_path IS NOT NULL),
    CHECK ((pid IS NULL) = (pgid IS NULL) AND (pid IS NULL) = (process_start_us IS NULL)),
    CHECK (started_at_ms IS NULL OR pid IS NOT NULL),
    CHECK (state <> 'starting' OR started_at_ms IS NULL),
    CHECK (state <> 'running' OR started_at_ms IS NOT NULL),
    CHECK ((state IN ('queued', 'starting', 'running', 'publishing')) = (finished_at_ms IS NULL)),
    CHECK (released_at_ms IS NULL OR finished_at_ms IS NOT NULL),
    CHECK (finished_at_ms IS NOT NULL OR
           (exit_code IS NULL AND term_signal IS NULL AND duration_ms IS NULL)),
    CHECK (exit_code IS NULL OR term_signal IS NULL),
    CHECK (state <> 'succeeded' OR (started_at_ms IS NOT NULL AND exit_code IS 0)),
    CHECK (state NOT IN ('failed', 'interrupted') OR reason IS NOT NULL)
) STRICT;

INSERT INTO jobs (job_id, task_id, request_id, request_digest, workload, pool, tool, root_path, cwd, state, reason, accepted_at_ms, started_at_ms, finished_at_ms, released_at_ms, pid, process_start_us, pgid, exit_code, term_signal, duration_ms, peak_rss_bytes, stdout_truncated, stderr_truncated) SELECT job_id, task_id, request_id, request_digest, workload, pool, tool, root_path, cwd, state, reason, accepted_at_ms, started_at_ms, finished_at_ms, released_at_ms, pid, process_start_us, pgid, exit_code, term_signal, duration_ms, peak_rss_bytes, stdout_truncated, stderr_truncated FROM jobs_v1 ORDER BY rowid;
DROP TABLE jobs_v1;
CREATE INDEX jobs_open ON jobs (pool,sequence) WHERE state <> 'queued' AND released_at_ms IS NULL;
CREATE UNIQUE INDEX jobs_root ON jobs (root_key) WHERE state <> 'queued' AND released_at_ms IS NULL;
CREATE INDEX jobs_history ON jobs (accepted_at_ms,sequence);
CREATE INDEX logs_expiry ON jobs(log_expires_at_ms) WHERE log_expires_at_ms IS NOT NULL;

CREATE TABLE artifacts (
    artifact_id TEXT PRIMARY KEY,
    job_id TEXT NOT NULL REFERENCES jobs(job_id),
    name TEXT NOT NULL,
    size INTEGER NOT NULL CHECK(size>=0),
    sha256 TEXT NOT NULL,
    expires_at_ms INTEGER NOT NULL,
    deleted INTEGER NOT NULL DEFAULT 0,
    UNIQUE(job_id,name)
) STRICT;
CREATE INDEX artifact_expiration ON artifacts(expires_at_ms) WHERE deleted=0;

PRAGMA user_version=2;
