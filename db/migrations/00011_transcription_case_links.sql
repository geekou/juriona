-- +goose Up
ALTER TABLE case_matters
    ADD COLUMN IF NOT EXISTS transcription_id uuid REFERENCES transcriptions(id) ON DELETE SET NULL;
CREATE UNIQUE INDEX IF NOT EXISTS case_matters_transcription_idx
    ON case_matters(case_id, transcription_id)
    WHERE transcription_id IS NOT NULL;

-- +goose Down
DROP INDEX IF EXISTS case_matters_transcription_idx;
ALTER TABLE case_matters DROP COLUMN IF EXISTS transcription_id;
