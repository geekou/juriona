-- +goose Up
CREATE TABLE agent_runtime_sessions (
    app_name text NOT NULL,
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    session_id text NOT NULL,
    state jsonb NOT NULL DEFAULT '{}'::jsonb,
    events jsonb NOT NULL DEFAULT '[]'::jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (app_name, user_id, session_id)
);

CREATE TABLE agent_runtime_memories (
    id text PRIMARY KEY,
    app_name text NOT NULL,
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    memory_data jsonb NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    deleted_at timestamptz
);
CREATE INDEX agent_runtime_memories_user_idx ON agent_runtime_memories(app_name, user_id, updated_at DESC) WHERE deleted_at IS NULL;

-- +goose Down
DROP TABLE IF EXISTS agent_runtime_memories, agent_runtime_sessions;
