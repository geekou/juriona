-- +goose Up
ALTER TABLE chat_sessions ADD COLUMN pinned_at timestamptz;
ALTER TABLE ai_sessions ADD COLUMN pinned_at timestamptz;
CREATE INDEX chat_sessions_pinned_order_idx ON chat_sessions(user_id, pinned_at DESC NULLS LAST, updated_at DESC, id DESC);
CREATE INDEX ai_sessions_pinned_order_idx ON ai_sessions(user_id, pinned_at DESC NULLS LAST, updated_at DESC, id DESC);

-- +goose Down
DROP INDEX ai_sessions_pinned_order_idx;
DROP INDEX chat_sessions_pinned_order_idx;
ALTER TABLE ai_sessions DROP COLUMN pinned_at;
ALTER TABLE chat_sessions DROP COLUMN pinned_at;
