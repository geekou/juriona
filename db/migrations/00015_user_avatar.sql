-- +goose Up
ALTER TABLE users ADD COLUMN avatar bytea
    CHECK (octet_length(avatar) BETWEEN 1 AND 2097152);

-- +goose Down
ALTER TABLE users DROP COLUMN avatar;
