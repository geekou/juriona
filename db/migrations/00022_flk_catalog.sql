-- +goose Up
ALTER TABLE legal_documents ADD COLUMN flk_version_id text;
ALTER TABLE legal_documents ADD COLUMN catalog_synced_at timestamptz;
CREATE UNIQUE INDEX legal_documents_flk_version_idx ON legal_documents(flk_version_id);

CREATE TABLE legal_originals (
    document_id uuid PRIMARY KEY REFERENCES legal_documents(id) ON DELETE CASCADE,
    storage_key text NOT NULL,
    byte_size bigint NOT NULL CHECK (byte_size > 0),
    downloaded_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX jobs_legal_original_idx ON jobs ((payload->>'lawId'), created_at DESC)
    WHERE kind='legal_original';
CREATE UNIQUE INDEX jobs_legal_original_active_idx ON jobs ((payload->>'lawId'))
    WHERE kind='legal_original' AND status IN ('queued','running');

-- +goose Down
DROP INDEX jobs_legal_original_active_idx;
DROP INDEX jobs_legal_original_idx;
DROP TABLE legal_originals;
DROP INDEX legal_documents_flk_version_idx;
ALTER TABLE legal_documents DROP COLUMN catalog_synced_at, DROP COLUMN flk_version_id;
