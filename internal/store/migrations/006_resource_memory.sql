-- Launch identity is independent of slot, connection and lease generation.
CREATE TABLE resource_instances (
    instance_id TEXT PRIMARY KEY,
    node TEXT NOT NULL,
    source TEXT NOT NULL,
    first_seen_ms INTEGER NOT NULL,
    last_sample_ms INTEGER NOT NULL,
    stopped_ms INTEGER
) STRICT;
-- One live launch can be reported by several independent catalogs.
CREATE TABLE instance_sources (
    instance_id TEXT NOT NULL REFERENCES resource_instances(instance_id),
    provider TEXT NOT NULL,
    sample_ms INTEGER NOT NULL,
    PRIMARY KEY(provider, instance_id)
) STRICT;
CREATE INDEX sources_by_instance ON instance_sources(instance_id);
CREATE TABLE instance_leases (
    generation TEXT PRIMARY KEY,
    acquire_id TEXT NOT NULL REFERENCES leases(acquire_id),
    instance_id TEXT REFERENCES resource_instances(instance_id)
) STRICT;
CREATE INDEX leases_by_instance ON instance_leases(instance_id);
CREATE INDEX instances_by_request ON instance_leases(acquire_id);

CREATE TABLE instance_observations (
    sequence INTEGER PRIMARY KEY,
    at_ms INTEGER NOT NULL,
    sample_ms INTEGER,
    provider TEXT NOT NULL,
    instance_id TEXT REFERENCES resource_instances(instance_id),
    generation TEXT REFERENCES instance_leases(generation),
    node TEXT NOT NULL,
    source TEXT NOT NULL,
    phase TEXT NOT NULL,
    quality TEXT NOT NULL,
    measured_bytes INTEGER CHECK(measured_bytes>=0),
    forecast_bytes INTEGER CHECK(forecast_bytes>=0),
    growth_bytes INTEGER AS (max(0,forecast_bytes-measured_bytes)),
    contribution_bytes INTEGER AS (max(measured_bytes,forecast_bytes)),
    underestimate_bytes INTEGER AS (max(0,measured_bytes-forecast_bytes)),
    latest INTEGER NOT NULL DEFAULT 1 CHECK(latest IN (0,1)),
    CHECK(instance_id IS NOT NULL OR generation IS NOT NULL)
) STRICT;
CREATE UNIQUE INDEX one_per_launch ON instance_observations(instance_id) WHERE latest=1;
CREATE UNIQUE INDEX one_per_preparation ON instance_observations(generation) WHERE latest=1 AND instance_id IS NULL;
CREATE INDEX current_by_provider ON instance_observations(provider) WHERE latest=1;

-- An offer is not an allocation. A preparation ceases to contribute as
-- soon as the process is identified, even across a coordinator restart.
CREATE VIEW current_instance_memory AS
SELECT o.*, l.acquire_id FROM instance_observations o
LEFT JOIN instance_leases l USING(generation)
WHERE o.latest=1 AND o.phase NOT IN ('offered','stopped') AND
 (o.instance_id IS NOT NULL OR
  (l.instance_id IS NULL AND EXISTS (SELECT 1 FROM lease_holds h JOIN leases USING(acquire_id)
    WHERE h.generation=o.generation AND leases.state='preparing')));
PRAGMA user_version=6;
