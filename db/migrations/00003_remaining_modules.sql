-- +goose Up

ALTER TABLE ai_write_proposals
    ADD COLUMN IF NOT EXISTS confirmed_by uuid REFERENCES users(id),
    ADD COLUMN IF NOT EXISTS result_resource_type text,
    ADD COLUMN IF NOT EXISTS result_resource_id uuid,
    ADD COLUMN IF NOT EXISTS updated_at timestamptz NOT NULL DEFAULT now();

CREATE TABLE financial_entries (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    owner_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    case_id uuid REFERENCES cases(id) ON DELETE SET NULL,
    entry_type text NOT NULL CHECK (entry_type IN ('income', 'expense')),
    amount_minor bigint NOT NULL CHECK (amount_minor >= 0),
    currency char(3) NOT NULL DEFAULT 'CNY',
    occurred_on date NOT NULL,
    category text NOT NULL DEFAULT 'general',
    description text,
    source text NOT NULL DEFAULT 'manual',
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    deleted_at timestamptz
);
CREATE INDEX financial_entries_owner_date_idx ON financial_entries(owner_id, occurred_on DESC) WHERE deleted_at IS NULL;
CREATE INDEX financial_entries_case_idx ON financial_entries(case_id, occurred_on DESC) WHERE deleted_at IS NULL;

CREATE TABLE bills (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    owner_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    case_id uuid REFERENCES cases(id) ON DELETE SET NULL,
    client_id uuid REFERENCES clients(id) ON DELETE SET NULL,
    bill_number text NOT NULL,
    status text NOT NULL DEFAULT 'draft' CHECK (status IN ('draft', 'issued', 'paid', 'void')),
    currency char(3) NOT NULL DEFAULT 'CNY',
    issued_on date,
    due_on date,
    notes text,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE(owner_id, bill_number)
);
CREATE TABLE bill_items (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    bill_id uuid NOT NULL REFERENCES bills(id) ON DELETE CASCADE,
    description text NOT NULL,
    quantity_minor bigint NOT NULL DEFAULT 1 CHECK (quantity_minor > 0),
    unit_amount_minor bigint NOT NULL CHECK (unit_amount_minor >= 0),
    amount_minor bigint NOT NULL CHECK (amount_minor >= 0),
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE bill_payments (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    bill_id uuid NOT NULL REFERENCES bills(id) ON DELETE CASCADE,
    amount_minor bigint NOT NULL CHECK (amount_minor > 0),
    paid_on date NOT NULL,
    note text,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE legal_sources (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    name text NOT NULL,
    base_url text,
    source_type text NOT NULL DEFAULT 'official',
    enabled boolean NOT NULL DEFAULT true,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE legal_documents (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    source_id uuid REFERENCES legal_sources(id) ON DELETE SET NULL,
    title text NOT NULL,
    document_type text NOT NULL DEFAULT 'law',
    issuing_authority text,
    document_number text,
    source_url text,
    published_on date,
    effective_on date,
    expired_on date,
    validity_status text NOT NULL DEFAULT 'in_force',
    verification_status text NOT NULL DEFAULT 'unverified' CHECK (verification_status IN ('unverified', 'verified', 'needs_review')),
    summary text,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX legal_documents_search_idx ON legal_documents USING gin ((title || ' ' || coalesce(document_number,'')) gin_trgm_ops);
CREATE TABLE legal_articles (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    document_id uuid NOT NULL REFERENCES legal_documents(id) ON DELETE CASCADE,
    article_number text NOT NULL,
    heading text,
    content text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE(document_id, article_number)
);
CREATE TABLE case_legal_links (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    case_id uuid NOT NULL REFERENCES cases(id) ON DELETE CASCADE,
    legal_document_id uuid NOT NULL REFERENCES legal_documents(id) ON DELETE CASCADE,
    legal_article_id uuid REFERENCES legal_articles(id) ON DELETE SET NULL,
    link_reason text,
    recommendation_source text NOT NULL DEFAULT 'manual',
    verification_status text NOT NULL DEFAULT 'unverified',
    linked_by uuid NOT NULL REFERENCES users(id),
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE(case_id, legal_document_id, legal_article_id)
);

CREATE TABLE news_items (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    source_id uuid REFERENCES legal_sources(id) ON DELETE SET NULL,
    title text NOT NULL,
    published_at timestamptz NOT NULL,
    source_name text NOT NULL,
    original_url text NOT NULL,
    summary text,
    content text,
    content_hash text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE(original_url),
    UNIQUE(content_hash)
);
CREATE INDEX news_items_published_idx ON news_items(published_at DESC);

CREATE TABLE templates (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    owner_id uuid REFERENCES users(id) ON DELETE SET NULL,
    category text NOT NULL DEFAULT 'general',
    name text NOT NULL,
    description text,
    visibility text NOT NULL DEFAULT 'shared' CHECK (visibility IN ('private', 'shared')),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE template_versions (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    template_id uuid NOT NULL REFERENCES templates(id) ON DELETE CASCADE,
    version_number integer NOT NULL,
    content text NOT NULL,
    created_by uuid REFERENCES users(id) ON DELETE SET NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE(template_id, version_number)
);

CREATE TABLE export_tasks (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    owner_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    export_type text NOT NULL,
    status text NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'running', 'completed', 'failed', 'expired')),
    filters jsonb NOT NULL DEFAULT '{}'::jsonb,
    file_path text,
    error_message text,
    expires_at timestamptz NOT NULL DEFAULT (now() + interval '24 hours'),
    created_at timestamptz NOT NULL DEFAULT now(),
    completed_at timestamptz
);
CREATE INDEX export_tasks_owner_idx ON export_tasks(owner_id, created_at DESC);

CREATE TABLE transcriptions (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    owner_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    case_id uuid REFERENCES cases(id) ON DELETE SET NULL,
    audio_storage_key text NOT NULL,
    audio_sha256 text NOT NULL,
    provider text NOT NULL DEFAULT 'local',
    status text NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'running', 'completed', 'failed', 'expired')),
    transcript text,
    external_sent boolean NOT NULL DEFAULT false,
    original_retained_until timestamptz,
    error_message text,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX transcriptions_owner_idx ON transcriptions(owner_id, created_at DESC);

CREATE TABLE file_scans (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    document_version_id uuid NOT NULL REFERENCES document_versions(id) ON DELETE CASCADE,
    status text NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'running', 'passed', 'failed')),
    scanner text NOT NULL DEFAULT 'basic',
    result text,
    created_at timestamptz NOT NULL DEFAULT now(),
    completed_at timestamptz,
    UNIQUE(document_version_id)
);

CREATE TABLE outbox_events (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    topic text NOT NULL,
    aggregate_type text,
    aggregate_id uuid,
    payload jsonb NOT NULL DEFAULT '{}'::jsonb,
    status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'published', 'failed')),
    attempts integer NOT NULL DEFAULT 0,
    available_at timestamptz NOT NULL DEFAULT now(),
    published_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX outbox_claim_idx ON outbox_events(status, available_at);

CREATE TABLE backup_runs (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    initiated_by uuid NOT NULL REFERENCES users(id),
    status text NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'running', 'verifying', 'succeeded', 'failed')),
    database_dump_path text,
    attachment_archive_path text,
    manifest_path text,
    encryption_key_version text,
    sha256 text,
    error_message text,
    created_at timestamptz NOT NULL DEFAULT now(),
    completed_at timestamptz
);
CREATE TABLE restore_runs (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    initiated_by uuid NOT NULL REFERENCES users(id),
    backup_run_id uuid REFERENCES backup_runs(id) ON DELETE SET NULL,
    status text NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'validating', 'awaiting_approval', 'switching', 'succeeded', 'failed', 'rolled_back')),
    error_message text,
    created_at timestamptz NOT NULL DEFAULT now(),
    completed_at timestamptz
);

CREATE TABLE mcp_configs (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name text NOT NULL,
    config_ciphertext bytea NOT NULL,
    key_version text,
    enabled boolean NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE(user_id, name)
);
CREATE TABLE skill_configs (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name text NOT NULL,
    content text NOT NULL,
    version integer NOT NULL DEFAULT 1,
    enabled boolean NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE(user_id, name)
);
CREATE TABLE ai_memories (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    scope text NOT NULL DEFAULT 'private',
    content text NOT NULL,
    source_run_id uuid REFERENCES ai_runs(id) ON DELETE SET NULL,
    expires_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX ai_memories_user_idx ON ai_memories(user_id, updated_at DESC);

CREATE TABLE mail_drafts (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    case_id uuid REFERENCES cases(id) ON DELETE SET NULL,
    to_addresses jsonb NOT NULL DEFAULT '[]'::jsonb,
    cc_addresses jsonb NOT NULL DEFAULT '[]'::jsonb,
    subject text NOT NULL DEFAULT '',
    body text NOT NULL DEFAULT '',
    status text NOT NULL DEFAULT 'draft' CHECK (status IN ('draft', 'sent', 'discarded')),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE mail_draft_attachments (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    draft_id uuid NOT NULL REFERENCES mail_drafts(id) ON DELETE CASCADE,
    document_version_id uuid NOT NULL REFERENCES document_versions(id) ON DELETE RESTRICT,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE(draft_id, document_version_id)
);

CREATE TABLE calculator_rule_sets (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    calculator_kind text NOT NULL,
    jurisdiction text NOT NULL DEFAULT 'CN_MAINLAND',
    name text NOT NULL,
    effective_from date NOT NULL,
    effective_to date,
    basis text NOT NULL,
    rule_config jsonb NOT NULL,
    verification_status text NOT NULL DEFAULT 'unverified' CHECK (verification_status IN ('unverified', 'verified', 'needs_review')),
    verified_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE(calculator_kind, jurisdiction, effective_from)
);
CREATE INDEX calculator_rule_sets_kind_idx ON calculator_rule_sets(calculator_kind, jurisdiction, effective_from DESC);

CREATE TABLE ai_external_files (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    document_version_id uuid NOT NULL REFERENCES document_versions(id) ON DELETE CASCADE,
    provider text NOT NULL,
    provider_file_id text NOT NULL,
    purpose text NOT NULL,
    expires_at timestamptz,
    deleted_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE(user_id, document_version_id, provider, purpose)
);

INSERT INTO calculator_rule_sets(calculator_kind,jurisdiction,name,effective_from,basis,rule_config,verification_status,verified_at)
VALUES
('litigation_fee','CN_MAINLAND','诉讼费用交纳办法（财产案件受理费）','2007-04-01','国务院令第481号《诉讼费用交纳办法》第十三条',
 '{"type":"progressive","fixed_minor":5000,"fixed_threshold_minor":1000000,"tiers":[{"up_to_minor":10000000,"rate_bps":250},{"up_to_minor":20000000,"rate_bps":200},{"up_to_minor":50000000,"rate_bps":150},{"up_to_minor":100000000,"rate_bps":100},{"up_to_minor":200000000,"rate_bps":90},{"up_to_minor":500000000,"rate_bps":80},{"up_to_minor":1000000000,"rate_bps":70},{"up_to_minor":2000000000,"rate_bps":60},{"up_to_minor":null,"rate_bps":50}]}', 'verified', now()),
('preservation_fee','CN_MAINLAND','诉讼费用交纳办法（申请保全措施）','2007-04-01','国务院令第481号《诉讼费用交纳办法》第十四条',
 '{"type":"progressive_cap","fixed_minor":3000,"fixed_threshold_minor":100000,"cap_minor":500000,"tiers":[{"up_to_minor":10000000,"rate_bps":100},{"up_to_minor":null,"rate_bps":50}]}', 'verified', now()),
('delay_interest','CN_MAINLAND','迟延履行期间债务利息','2014-08-01','最高人民法院法释〔2014〕8号第一条',
 '{"type":"daily_rate","daily_rate_numerator":175,"daily_rate_denominator":1000000}', 'verified', now())
ON CONFLICT DO NOTHING;

-- +goose Down
DROP TABLE IF EXISTS mail_draft_attachments, mail_drafts, ai_memories, skill_configs, mcp_configs,
    restore_runs, backup_runs, outbox_events, file_scans, transcriptions, export_tasks,
    template_versions, templates, news_items, case_legal_links, legal_articles, legal_documents,
    legal_sources, bill_payments, bill_items, bills, financial_entries CASCADE;
