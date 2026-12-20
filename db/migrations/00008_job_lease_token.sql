-- +goose Up
ALTER TABLE jobs ADD COLUMN IF NOT EXISTS lease_token uuid;
CREATE INDEX IF NOT EXISTS jobs_lease_idx ON jobs(id, lease_token);

-- +goose Down
DROP INDEX IF EXISTS jobs_lease_idx;
ALTER TABLE jobs DROP COLUMN IF EXISTS lease_token;
