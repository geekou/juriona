-- +goose Up
-- +goose StatementBegin
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'cases_business_type_check') THEN
        ALTER TABLE cases ADD CONSTRAINT cases_business_type_check
            CHECK (business_type IN ('litigation', 'consultation', 'preservation', 'filing', 'other')) NOT VALID;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'cases_stage_check') THEN
        ALTER TABLE cases ADD CONSTRAINT cases_stage_check
            CHECK (stage IN ('intake', 'preparation', 'trial', 'execution', 'closed')) NOT VALID;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'calendar_events_time_range_check') THEN
        ALTER TABLE calendar_events ADD CONSTRAINT calendar_events_time_range_check
            CHECK (starts_at IS NULL OR ends_at IS NULL OR ends_at >= starts_at) NOT VALID;
    END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
ALTER TABLE calendar_events DROP CONSTRAINT IF EXISTS calendar_events_time_range_check;
ALTER TABLE cases DROP CONSTRAINT IF EXISTS cases_stage_check;
ALTER TABLE cases DROP CONSTRAINT IF EXISTS cases_business_type_check;
