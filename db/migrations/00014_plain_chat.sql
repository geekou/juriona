-- +goose Up
CREATE TABLE chat_sessions (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    title text NOT NULL DEFAULT '' CHECK (char_length(title) <= 120),
    turns integer NOT NULL DEFAULT 0 CHECK (turns >= 0),
    generation uuid,
    lease_until timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CHECK ((generation IS NULL) = (lease_until IS NULL))
);
CREATE INDEX chat_sessions_owner_idx ON chat_sessions(user_id, updated_at DESC, id DESC);

-- A completed question and answer form one indivisible history entry.
CREATE TABLE chat_turns (
    chat_id uuid NOT NULL REFERENCES chat_sessions(id) ON DELETE CASCADE,
    turn integer NOT NULL CHECK (turn > 0),
    question text NOT NULL,
    answer text NOT NULL,
    model text NOT NULL,
    finish_reason text NOT NULL CHECK (finish_reason IN ('stop', 'length')),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (chat_id, turn)
);

-- +goose Down
DROP TABLE chat_turns;
DROP TABLE chat_sessions;
