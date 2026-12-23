CREATE TABLE leases (
    sequence INTEGER PRIMARY KEY AUTOINCREMENT,
    acquire_id TEXT NOT NULL UNIQUE,
    request_id TEXT NOT NULL UNIQUE,
    state TEXT NOT NULL,
    record TEXT NOT NULL CHECK(json_valid(record))
) STRICT;
CREATE INDEX lease_state ON leases(state,sequence);

-- Each active offer, preparation and cleanup excludes other generations.
CREATE TABLE lease_holds (
    provider TEXT NOT NULL,
    resource TEXT NOT NULL,
    generation TEXT NOT NULL UNIQUE,
    acquire_id TEXT NOT NULL REFERENCES leases(acquire_id),
    PRIMARY KEY(provider,resource)
) STRICT;
CREATE INDEX holds_by_request ON lease_holds(acquire_id);

CREATE TABLE renewals (
    request_id TEXT PRIMARY KEY,
    acquire_id TEXT NOT NULL REFERENCES leases(acquire_id),
    expires_at_ms INTEGER NOT NULL
) STRICT;

PRAGMA user_version=3;
