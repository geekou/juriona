-- +goose Up
-- A resource is authoritative for its queue entry, including cancellation from
-- another process. Write the terminal event and job status in the same commit.
CREATE INDEX jobs_resource_idx ON jobs(kind, (payload->>'runId'), (payload->>'jobId'), (payload->>'transcriptionId'));

-- +goose StatementBegin
CREATE FUNCTION juriona_finish_external_job() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    job_kind text := TG_ARGV[0];
    resource_key text := TG_ARGV[1];
BEGIN
    IF OLD.status IN ('completed','failed') AND NEW.status <> OLD.status THEN
        RAISE EXCEPTION 'cannot restart a terminal external job';
    END IF;
    IF NEW.status NOT IN ('completed','failed') OR NEW.status = OLD.status THEN
        RETURN NEW;
    END IF;
    IF job_kind = 'ai_run' AND NEW.status = 'failed' THEN
        INSERT INTO ai_run_events(run_id,sequence,event_type,data)
        SELECT NEW.id,COALESCE(MAX(sequence),0)+1,'run.failed',
               jsonb_build_object('code',NEW.error_code,'message',NEW.error_message)
        FROM ai_run_events WHERE run_id=NEW.id
        HAVING count(*) FILTER (WHERE event_type IN ('run.failed','run.completed'))=0;
    END IF;
    UPDATE jobs SET status=NEW.status, completed_at=now(), error_message=NEW.error_message,
                    locked_at=NULL, lease_token=NULL
      WHERE kind=job_kind AND payload->>resource_key=NEW.id::text AND status IN ('queued','running');
    RETURN NEW;
END $$;
-- +goose StatementEnd

CREATE TRIGGER ai_run_finished AFTER UPDATE OF status ON ai_runs
    FOR EACH ROW EXECUTE FUNCTION juriona_finish_external_job('ai_run','runId');
CREATE TRIGGER document_job_finished AFTER UPDATE OF status ON document_ai_jobs
    FOR EACH ROW EXECUTE FUNCTION juriona_finish_external_job('document_ocr','jobId');
CREATE TRIGGER transcription_finished AFTER UPDATE OF status ON transcriptions
    FOR EACH ROW EXECUTE FUNCTION juriona_finish_external_job('transcription','transcriptionId');

-- A pre-queue run has no recoverable worker lease. Do not replay its request.
UPDATE ai_runs r SET status='failed',error_code='AI_INTERRUPTED',
    error_message='previous execution interrupted; check provider before retrying',completed_at=now()
WHERE status IN ('queued','running') AND NOT EXISTS (
    SELECT FROM jobs j WHERE j.kind='ai_run' AND j.payload->>'runId'=r.id::text AND j.status IN ('queued','running'));
UPDATE document_ai_jobs d SET status='failed',error_message='previous execution interrupted',completed_at=now()
WHERE status IN ('queued','running') AND NOT EXISTS (
    SELECT FROM jobs j WHERE j.kind='document_ocr' AND j.payload->>'jobId'=d.id::text AND j.status IN ('queued','running'));
UPDATE transcriptions t SET status='failed',error_message='previous execution interrupted',updated_at=now()
WHERE status IN ('queued','running') AND NOT EXISTS (
    SELECT FROM jobs j WHERE j.kind='transcription' AND j.payload->>'transcriptionId'=t.id::text AND j.status IN ('queued','running'));

WITH results AS (
    SELECT 'ai_run' AS kind, 'runId' AS field, id, status, error_message FROM ai_runs
    UNION ALL SELECT 'document_ocr','jobId',id,status,error_message FROM document_ai_jobs
    UNION ALL SELECT 'transcription','transcriptionId',id,status,error_message FROM transcriptions
)
UPDATE jobs j SET status=r.status,error_message=r.error_message,completed_at=coalesce(j.completed_at,now()),
    locked_at=NULL,lease_token=NULL FROM results r
WHERE j.kind=r.kind AND j.payload->>r.field=r.id::text AND r.status IN ('completed','failed') AND j.status<>r.status;
INSERT INTO ai_run_events(run_id,sequence,event_type,data)
SELECT r.id,coalesce(max(e.sequence),0)+1,'run.failed',jsonb_build_object('code',r.error_code,'message',r.error_message)
FROM ai_runs r LEFT JOIN ai_run_events e ON e.run_id=r.id WHERE r.status='failed'
GROUP BY r.id HAVING count(*) FILTER (WHERE e.event_type IN ('run.failed','run.completed'))=0;

-- +goose Down
DROP TRIGGER transcription_finished ON transcriptions;
DROP TRIGGER document_job_finished ON document_ai_jobs;
DROP TRIGGER ai_run_finished ON ai_runs;
DROP FUNCTION juriona_finish_external_job();
DROP INDEX jobs_resource_idx;
