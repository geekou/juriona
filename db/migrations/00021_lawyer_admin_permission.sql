-- +goose Up
ALTER TABLE users ADD COLUMN is_admin boolean NOT NULL DEFAULT false;
UPDATE users SET role='lawyer', is_admin=true WHERE role='admin';
ALTER TABLE users DROP CONSTRAINT users_role_check;
ALTER TABLE users ADD CONSTRAINT users_role_check CHECK (role='lawyer');

-- +goose Down
ALTER TABLE users DROP CONSTRAINT users_role_check;
UPDATE users SET role='admin' WHERE is_admin;
ALTER TABLE users ADD CONSTRAINT users_role_check CHECK (role IN ('lawyer','admin'));
ALTER TABLE users DROP COLUMN is_admin;
