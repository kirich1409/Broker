-- The migration runner owns BEGIN IMMEDIATE, version checks and COMMIT.
CREATE TABLE jobs (
    job_id              TEXT PRIMARY KEY CHECK (length(job_id) > 0),
    task_id             TEXT CHECK (length(task_id) BETWEEN 1 AND 128),
    request_id          TEXT NOT NULL UNIQUE CHECK (length(request_id) BETWEEN 1 AND 128),
    request_digest      BLOB NOT NULL CHECK (length(request_digest) = 32),
    workload            TEXT NOT NULL CHECK (length(workload) > 0),
    pool                TEXT NOT NULL CHECK (length(pool) > 0),
    tool                TEXT NOT NULL CHECK (length(tool) > 0),
    root_path           TEXT,
    cwd                 TEXT NOT NULL CHECK (substr(cwd, 1, 1) = '/'),
    state               TEXT NOT NULL CHECK (state IN (
                            'starting', 'running', 'succeeded', 'failed', 'interrupted'
                        )),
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
    CHECK ((state IN ('starting', 'running')) = (finished_at_ms IS NULL)),
    CHECK (released_at_ms IS NULL OR finished_at_ms IS NOT NULL),
    CHECK (finished_at_ms IS NOT NULL OR
           (exit_code IS NULL AND term_signal IS NULL AND duration_ms IS NULL)),
    CHECK (exit_code IS NULL OR term_signal IS NULL),
    CHECK (state <> 'succeeded' OR (started_at_ms IS NOT NULL AND exit_code IS 0)),
    CHECK (state NOT IN ('failed', 'interrupted') OR reason IS NOT NULL)
) STRICT;

-- Stage 1 has one slot. A finished job may still be awaiting cleanup.
CREATE UNIQUE INDEX jobs_single_slot ON jobs ((1)) WHERE released_at_ms IS NULL;

PRAGMA user_version = 1;
