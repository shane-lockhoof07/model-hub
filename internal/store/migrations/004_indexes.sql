-- Deleting a job makes Postgres look for rows that point at it. Without an
-- index on each of these columns that is a scan of the whole table per
-- deleted job, which the 90-day clean-up pays for every row it removes.
CREATE INDEX jobs_superseded_by ON jobs (superseded_by) WHERE superseded_by IS NOT NULL;
CREATE INDEX requests_job ON requests (job_id);
CREATE INDEX actions_result_job ON actions (result_job_id) WHERE result_job_id IS NOT NULL;
