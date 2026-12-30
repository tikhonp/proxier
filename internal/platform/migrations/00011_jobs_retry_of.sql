-- +goose Up

-- Without this index, SQLite scans all jobs for retries each time it
-- deletes a job and clears references to it.
CREATE INDEX jobs_retry_of ON jobs (retry_of) WHERE retry_of IS NOT NULL;

-- +goose Down
DROP INDEX jobs_retry_of;
