-- +goose Up
CREATE TABLE ai_temporary_attachments (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    base_url text NOT NULL,
    provider_file_id text NOT NULL,
    filename text NOT NULL,
    byte_size bigint NOT NULL CHECK (byte_size > 0),
    expires_at timestamptz NOT NULL
);
CREATE INDEX ai_temporary_attachments_expiry_idx ON ai_temporary_attachments(expires_at);
CREATE INDEX ai_temporary_attachments_owner_idx ON ai_temporary_attachments(user_id);
ALTER TABLE chat_turns ADD COLUMN sources jsonb NOT NULL DEFAULT '[]'::jsonb;
ALTER TABLE chat_turns ADD COLUMN attachments jsonb NOT NULL DEFAULT '[]'::jsonb;
CREATE INDEX ai_runs_session_history_idx ON ai_runs(session_id, created_at, id);

-- +goose Down
DROP INDEX ai_runs_session_history_idx;
ALTER TABLE chat_turns DROP COLUMN attachments;
ALTER TABLE chat_turns DROP COLUMN sources;
DROP TABLE ai_temporary_attachments;
