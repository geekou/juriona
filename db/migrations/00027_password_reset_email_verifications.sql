-- +goose Up
CREATE TABLE password_reset_email_verifications (
    email text PRIMARY KEY,
    code_ciphertext bytea NOT NULL,
    key_version text,
    expires_at timestamptz NOT NULL,
    last_sent_at timestamptz NOT NULL,
    failed_attempts integer NOT NULL DEFAULT 0 CHECK (failed_attempts >= 0),
    consumed_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX password_reset_email_verifications_cleanup_idx ON password_reset_email_verifications(updated_at);

-- +goose Down
DROP INDEX password_reset_email_verifications_cleanup_idx;
DROP TABLE password_reset_email_verifications;
