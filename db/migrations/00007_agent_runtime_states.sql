-- +goose Up
CREATE TABLE agent_runtime_app_states (
    app_name text NOT NULL,
    state_key text NOT NULL,
    state_value bytea,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (app_name, state_key)
);

CREATE TABLE agent_runtime_user_states (
    app_name text NOT NULL,
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    state_key text NOT NULL,
    state_value bytea,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (app_name, user_id, state_key)
);

-- +goose Down
DROP TABLE IF EXISTS agent_runtime_user_states, agent_runtime_app_states;
