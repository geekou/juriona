-- +goose Up
CREATE UNIQUE INDEX jobs_legal_catalog_active_idx ON jobs (kind)
    WHERE kind='legal_catalog' AND status IN ('queued','running');

-- +goose Down
DROP INDEX jobs_legal_catalog_active_idx;
