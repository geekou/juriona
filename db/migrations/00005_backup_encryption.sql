-- +goose Up
ALTER TABLE backup_runs
    ADD COLUMN IF NOT EXISTS encrypted_data_key bytea,
    ADD COLUMN IF NOT EXISTS encryption_algorithm text NOT NULL DEFAULT 'AES-256-GCM-CHUNKED';

-- +goose Down
ALTER TABLE backup_runs
    DROP COLUMN IF EXISTS encrypted_data_key,
    DROP COLUMN IF EXISTS encryption_algorithm;
