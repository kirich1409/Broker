-- Append only. Existing snapshots cannot establish historical transition times.
CREATE TABLE lease_events (
    sequence INTEGER PRIMARY KEY,
    acquire_id TEXT NOT NULL REFERENCES leases(acquire_id),
    at_ms INTEGER NOT NULL,
    kind TEXT NOT NULL,
    state TEXT NOT NULL,
    reason TEXT NOT NULL,
    expires_at_ms INTEGER,
    resources TEXT NOT NULL CHECK(json_valid(resources)),
    jobs TEXT NOT NULL CHECK(json_valid(jobs))
) STRICT;
CREATE INDEX lease_timeline ON lease_events(acquire_id, sequence);
CREATE INDEX lease_event_time ON lease_events(at_ms);
PRAGMA user_version=4;
