-- +goose Up
CREATE TABLE document_ai_jobs (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    owner_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    document_id uuid NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
    document_version_id uuid NOT NULL REFERENCES document_versions(id) ON DELETE CASCADE,
    kind text NOT NULL CHECK (kind IN ('ocr', 'parse')),
    purpose text NOT NULL DEFAULT 'text_recognition',
    provider text NOT NULL DEFAULT 'deepseek',
    status text NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'running', 'completed', 'failed')),
    result jsonb,
    error_message text,
    created_at timestamptz NOT NULL DEFAULT now(),
    completed_at timestamptz
);
CREATE INDEX document_ai_jobs_owner_idx ON document_ai_jobs(owner_id, created_at DESC);

-- +goose Down
DROP TABLE IF EXISTS document_ai_jobs;
