-- +goose Up
ALTER TABLE case_matters ADD COLUMN IF NOT EXISTS transcript text;

ALTER TABLE mail_drafts DROP CONSTRAINT IF EXISTS mail_drafts_status_check;
ALTER TABLE mail_drafts ADD CONSTRAINT mail_drafts_status_check CHECK (status IN ('draft', 'sending', 'sent', 'sent_unknown', 'discarded'));
ALTER TABLE mail_drafts ADD COLUMN IF NOT EXISTS sending_started_at timestamptz;
ALTER TABLE mail_drafts ADD COLUMN IF NOT EXISTS sending_token uuid;

WITH duplicate_jobs AS (
    SELECT id, row_number() OVER (PARTITION BY document_version_id, purpose ORDER BY created_at, id) AS row_number
    FROM document_ai_jobs
    WHERE status IN ('queued', 'running')
)
UPDATE document_ai_jobs
SET status='failed', error_message='duplicate active OCR job superseded during migration', completed_at=now()
WHERE id IN (SELECT id FROM duplicate_jobs WHERE row_number > 1);

CREATE UNIQUE INDEX IF NOT EXISTS document_ai_jobs_active_ocr_idx
    ON document_ai_jobs(document_version_id, purpose)
    WHERE status IN ('queued', 'running');

-- +goose Down
DROP INDEX IF EXISTS document_ai_jobs_active_ocr_idx;
ALTER TABLE mail_drafts DROP COLUMN IF EXISTS sending_token;
ALTER TABLE mail_drafts DROP COLUMN IF EXISTS sending_started_at;
ALTER TABLE mail_drafts DROP CONSTRAINT IF EXISTS mail_drafts_status_check;
UPDATE mail_drafts SET status='sent' WHERE status='sent_unknown';
ALTER TABLE mail_drafts ADD CONSTRAINT mail_drafts_status_check CHECK (status IN ('draft', 'sent', 'discarded'));
ALTER TABLE case_matters DROP COLUMN IF EXISTS transcript;
