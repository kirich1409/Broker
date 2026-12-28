-- Immutable decision inputs. A blocked job can get one new observation when
-- admitted, never a retrospective result for its counterfactual first start.
CREATE TABLE memory_forecasts (
    job_id TEXT NOT NULL REFERENCES jobs(job_id),
    phase TEXT NOT NULL CHECK(phase IN ('blocked','launch')),
    cohort BLOB CHECK(length(cohort)=32),
    forecast TEXT NOT NULL CHECK(json_valid(forecast)),
    at_ms INTEGER AS (json_extract(forecast,'$.at-ms')),
    version TEXT AS (json_extract(forecast,'$.version')),
    growth_bytes INTEGER AS (json_extract(forecast,'$.growth-bytes')),
    PRIMARY KEY (job_id,phase)
) STRICT;
CREATE INDEX memory_history ON memory_forecasts(version,cohort,at_ms DESC)
    WHERE phase='launch' AND cohort IS NOT NULL;
CREATE INDEX current_memory_sequence ON instance_observations(sequence DESC)
    WHERE latest=1 AND phase NOT IN ('offered','stopped');

-- One eligibility rule for training, individual scores and aggregate reports.
-- Unknown shared attribution means only the process group was observed.
CREATE VIEW memory_results AS
SELECT f.job_id,f.phase,f.forecast,f.at_ms,f.version,f.cohort,f.growth_bytes,j.finished_at_ms,
 CASE WHEN f.phase='launch' AND f.cohort IS NOT NULL AND j.state='succeeded'
    AND j.started_at_ms>=f.at_ms AND j.duration_ms>=500
    AND json_extract(j.group_memory,'$.quality')='sampled'
    AND json_extract(j.group_memory,'$.shared-attribution')='unknown'
    AND json_extract(j.group_memory,'$.unattributed-processes-at-peak')=0
    AND json_extract(j.group_memory,'$.unattributed-peak-bytes') IS NULL
    AND json_extract(j.group_memory,'$.samples')>=2
    AND json_extract(j.group_memory,'$.missed')=0
    AND json_extract(j.group_memory,'$.processes-at-peak')>0
    AND json_extract(j.group_memory,'$.peak-at-ms') BETWEEN j.started_at_ms AND j.finished_at_ms
    AND json_type(j.group_memory,'$.peak-footprint-bytes')='integer'
    AND json_extract(j.group_memory,'$.peak-footprint-bytes')>0
 THEN json_extract(j.group_memory,'$.peak-footprint-bytes') END AS observed_bytes
FROM memory_forecasts f JOIN jobs j USING(job_id);
PRAGMA user_version=7;
