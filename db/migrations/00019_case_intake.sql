-- +goose Up
ALTER TABLE clients ADD CONSTRAINT clients_id_owner_key UNIQUE (id, owner_id);

ALTER TABLE cases
    ADD COLUMN case_number text,
    ADD COLUMN court_case_number text,
    ADD COLUMN case_category text,
    ADD COLUMN proceeding_type text,
    ADD COLUMN client_id uuid,
    ADD COLUMN engagement_date date,
    ADD COLUMN representation_side text,
    ADD COLUMN representation_authority text,
    ADD COLUMN court_division text,
    ADD COLUMN court_address text,
    ADD COLUMN judge_name text,
    ADD COLUMN judge_phone text,
    ADD COLUMN clerk_name text,
    ADD COLUMN clerk_phone text,
    ADD COLUMN intake_date date,
    ADD COLUMN filing_date date,
    ADD COLUMN hearing_at timestamptz,
    ADD COLUMN limitation_date date,
    ADD COLUMN facts text,
    ADD COLUMN claims text,
    ADD COLUMN dispute_issues text,
    ADD COLUMN opposing_lawyer_name text,
    ADD COLUMN opposing_law_firm text,
    ADD COLUMN opposing_lawyer_phone text,
    ADD CONSTRAINT cases_client_owner_fk FOREIGN KEY (client_id, owner_id) REFERENCES clients(id, owner_id);

CREATE INDEX cases_client_owner_idx ON cases(client_id, owner_id) WHERE client_id IS NOT NULL;

-- +goose Down
DROP INDEX cases_client_owner_idx;
ALTER TABLE cases
    DROP CONSTRAINT cases_client_owner_fk,
    DROP COLUMN case_number,
    DROP COLUMN court_case_number,
    DROP COLUMN case_category,
    DROP COLUMN proceeding_type,
    DROP COLUMN client_id,
    DROP COLUMN engagement_date,
    DROP COLUMN representation_side,
    DROP COLUMN representation_authority,
    DROP COLUMN court_division,
    DROP COLUMN court_address,
    DROP COLUMN judge_name,
    DROP COLUMN judge_phone,
    DROP COLUMN clerk_name,
    DROP COLUMN clerk_phone,
    DROP COLUMN intake_date,
    DROP COLUMN filing_date,
    DROP COLUMN hearing_at,
    DROP COLUMN limitation_date,
    DROP COLUMN facts,
    DROP COLUMN claims,
    DROP COLUMN dispute_issues,
    DROP COLUMN opposing_lawyer_name,
    DROP COLUMN opposing_law_firm,
    DROP COLUMN opposing_lawyer_phone;
ALTER TABLE clients DROP CONSTRAINT clients_id_owner_key;
