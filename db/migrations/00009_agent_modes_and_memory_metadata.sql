-- +goose Up
ALTER TABLE ai_runs
    ADD COLUMN IF NOT EXISTS agent_mode text NOT NULL DEFAULT 'coordinator';

ALTER TABLE ai_memories
    ADD COLUMN IF NOT EXISTS metadata jsonb NOT NULL DEFAULT '{}'::jsonb;

-- Move memories created by the original framework adapter into Juriona's
-- user-visible memory table before the adapter switches to ai_memories.
INSERT INTO ai_memories(id,user_id,scope,content,metadata)
SELECT gen_random_uuid(), legacy.user_id, 'private',
       COALESCE(NULLIF(legacy.memory_data->>'memory',''), 'Imported agent memory'),
       legacy.memory_data
FROM agent_runtime_memories legacy
WHERE legacy.deleted_at IS NULL
  AND NOT EXISTS (
      SELECT 1
      FROM ai_memories current_memory
      WHERE current_memory.user_id=legacy.user_id
        AND current_memory.content=COALESCE(NULLIF(legacy.memory_data->>'memory',''), 'Imported agent memory')
  );

-- +goose Down
ALTER TABLE ai_memories DROP COLUMN IF EXISTS metadata;
ALTER TABLE ai_runs DROP COLUMN IF EXISTS agent_mode;
