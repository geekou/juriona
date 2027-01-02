-- +goose Up
CREATE TABLE signup_email_verifications (
    email text PRIMARY KEY,
    invitation_id uuid NOT NULL REFERENCES invitations(id) ON DELETE CASCADE,
    code_ciphertext bytea NOT NULL,
    key_version text,
    expires_at timestamptz NOT NULL,
    last_sent_at timestamptz NOT NULL,
    failed_attempts integer NOT NULL DEFAULT 0 CHECK (failed_attempts >= 0),
    consumed_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX signup_email_verifications_invitation_idx ON signup_email_verifications(invitation_id,last_sent_at DESC);
CREATE INDEX signup_email_verifications_cleanup_idx ON signup_email_verifications(updated_at);

CREATE TABLE signup_email_invitation_limits (
    invitation_id uuid PRIMARY KEY REFERENCES invitations(id) ON DELETE CASCADE,
    last_sent_at timestamptz NOT NULL
);

-- +goose Down
DROP TABLE signup_email_invitation_limits;
DROP INDEX signup_email_verifications_cleanup_idx;
DROP TABLE signup_email_verifications;
