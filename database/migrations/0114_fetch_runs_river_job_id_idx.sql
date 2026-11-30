CREATE INDEX CONCURRENTLY IF NOT EXISTS fetch_runs_river_job_id_idx ON fetch_runs (river_job_id, id DESC) WHERE river_job_id IS NOT NULL;
