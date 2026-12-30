-- +goose Up
ALTER TABLE users
    ALTER COLUMN email DROP NOT NULL,
    ADD COLUMN phone text,
    ADD COLUMN username text,
    ADD CONSTRAINT users_has_identifier CHECK (num_nonnulls(email, phone, username) > 0);
CREATE UNIQUE INDEX users_phone_idx ON users (phone) WHERE phone IS NOT NULL;
CREATE UNIQUE INDEX users_username_lower_idx ON users (lower(username)) WHERE username IS NOT NULL;

-- Keep the restriction on invitations issued before this migration.
ALTER TABLE invitations ALTER COLUMN email DROP NOT NULL;

-- +goose Down
-- These constraints intentionally fail if rollback would strand accounts or invitations.
ALTER TABLE invitations ALTER COLUMN email SET NOT NULL;
ALTER TABLE users ALTER COLUMN email SET NOT NULL;
DROP INDEX users_username_lower_idx;
DROP INDEX users_phone_idx;
ALTER TABLE users
    DROP CONSTRAINT users_has_identifier,
    DROP COLUMN username,
    DROP COLUMN phone;
