-- Exclude the last evidence for every launch without a confirmed stop,
-- even when its provider has disappeared.
CREATE INDEX memory_expiry ON instance_observations(at_ms,sequence)
    WHERE latest=0 OR phase='stopped' OR instance_id IS NULL;
PRAGMA user_version=8;
