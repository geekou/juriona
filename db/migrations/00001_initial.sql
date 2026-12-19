-- +goose Up
CREATE EXTENSION IF NOT EXISTS pgcrypto;
CREATE EXTENSION IF NOT EXISTS pg_trgm;

CREATE TABLE users (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    email text NOT NULL,
    display_name text NOT NULL,
    password_hash text NOT NULL,
    role text NOT NULL CHECK (role IN ('lawyer', 'admin')),
    status text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'disabled')),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX users_email_lower_idx ON users (lower(email));

CREATE TABLE invitations (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    email text NOT NULL,
    token_hash bytea NOT NULL UNIQUE,
    invited_by uuid NOT NULL REFERENCES users(id),
    expires_at timestamptz NOT NULL,
    used_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX invitations_email_idx ON invitations (lower(email));

CREATE TABLE auth_sessions (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    access_token_hash bytea NOT NULL UNIQUE,
    refresh_token_hash bytea NOT NULL UNIQUE,
    access_expires_at timestamptz NOT NULL,
    refresh_expires_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    last_seen_at timestamptz NOT NULL DEFAULT now(),
    revoked_at timestamptz
);
CREATE INDEX auth_sessions_access_idx ON auth_sessions (access_token_hash, revoked_at);
CREATE INDEX auth_sessions_refresh_idx ON auth_sessions (refresh_token_hash, revoked_at);

CREATE TABLE clients (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    owner_id uuid NOT NULL REFERENCES users(id),
    name text NOT NULL,
    client_type text NOT NULL DEFAULT 'individual' CHECK (client_type IN ('individual', 'company', 'other')),
    phone text,
    email text,
    address text,
    notes text,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    deleted_at timestamptz
);
CREATE INDEX clients_owner_idx ON clients(owner_id, created_at DESC) WHERE deleted_at IS NULL;

CREATE TABLE cases (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    owner_id uuid NOT NULL REFERENCES users(id),
    title text NOT NULL,
    cause text,
    business_type text NOT NULL DEFAULT 'consultation',
    stage text NOT NULL DEFAULT 'intake',
    status text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'closed', 'archived')),
    court_name text,
    private_notes text,
    version bigint NOT NULL DEFAULT 1,
    closed_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    deleted_at timestamptz
);
CREATE INDEX cases_owner_idx ON cases(owner_id, created_at DESC) WHERE deleted_at IS NULL;
CREATE INDEX cases_search_idx ON cases USING gin ((title || ' ' || coalesce(cause, '')) gin_trgm_ops);

CREATE TABLE case_collaborations (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    case_id uuid NOT NULL REFERENCES cases(id) ON DELETE CASCADE,
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    granted_by uuid NOT NULL REFERENCES users(id),
    can_download_documents boolean NOT NULL DEFAULT false,
    granted_at timestamptz NOT NULL DEFAULT now(),
    revoked_at timestamptz,
    UNIQUE (case_id, user_id)
);
CREATE INDEX case_collaborations_active_idx ON case_collaborations(case_id, user_id) WHERE revoked_at IS NULL;

CREATE TABLE case_matters (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    case_id uuid NOT NULL REFERENCES cases(id) ON DELETE CASCADE,
    matter_type text NOT NULL CHECK (matter_type IN ('litigation', 'consultation', 'preservation', 'filing', 'other')),
    status text NOT NULL DEFAULT 'pending',
    title text NOT NULL,
    owner_id uuid NOT NULL REFERENCES users(id),
    due_date date,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX case_matters_case_idx ON case_matters(case_id, created_at);

CREATE TABLE case_proceedings (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    case_id uuid NOT NULL REFERENCES cases(id) ON DELETE CASCADE,
    proceeding_type text NOT NULL,
    court_name text,
    court_case_number text,
    stage text,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE case_parties (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    case_id uuid NOT NULL REFERENCES cases(id) ON DELETE CASCADE,
    client_id uuid REFERENCES clients(id),
    name text NOT NULL,
    party_role text NOT NULL,
    necessary_fields jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX case_parties_case_idx ON case_parties(case_id, name);
CREATE INDEX case_parties_name_idx ON case_parties(lower(name));

CREATE TABLE case_representations (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    case_id uuid NOT NULL REFERENCES cases(id) ON DELETE CASCADE,
    lawyer_id uuid NOT NULL REFERENCES users(id),
    representation_role text NOT NULL,
    is_current boolean NOT NULL DEFAULT true,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE case_transitions (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    case_id uuid NOT NULL REFERENCES cases(id) ON DELETE CASCADE,
    actor_id uuid NOT NULL REFERENCES users(id),
    from_business_type text,
    to_business_type text,
    from_stage text,
    to_stage text,
    reason text,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE calendar_events (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    owner_id uuid NOT NULL REFERENCES users(id),
    case_id uuid REFERENCES cases(id) ON DELETE CASCADE,
    title text NOT NULL,
    description text,
    starts_at timestamptz,
    ends_at timestamptz,
    due_date date,
    visibility text NOT NULL DEFAULT 'private' CHECK (visibility IN ('private', 'collaborative')),
    status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'completed', 'cancelled')),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX calendar_events_owner_idx ON calendar_events(owner_id, due_date, starts_at);
CREATE INDEX calendar_events_case_idx ON calendar_events(case_id, due_date) WHERE visibility = 'collaborative';

CREATE TABLE tasks (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    owner_id uuid NOT NULL REFERENCES users(id),
    case_id uuid REFERENCES cases(id) ON DELETE CASCADE,
    title text NOT NULL,
    description text,
    due_at timestamptz,
    visibility text NOT NULL DEFAULT 'private' CHECK (visibility IN ('private', 'collaborative')),
    status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'completed', 'cancelled')),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX tasks_owner_idx ON tasks(owner_id, due_at);
CREATE INDEX tasks_case_idx ON tasks(case_id, due_at) WHERE visibility = 'collaborative';

CREATE TABLE documents (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    case_id uuid NOT NULL REFERENCES cases(id) ON DELETE CASCADE,
    owner_id uuid NOT NULL REFERENCES users(id),
    title text NOT NULL,
    visibility text NOT NULL DEFAULT 'private' CHECK (visibility IN ('private', 'shared')),
    download_allowed boolean NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    deleted_at timestamptz
);
CREATE INDEX documents_case_idx ON documents(case_id, created_at DESC) WHERE deleted_at IS NULL;

CREATE TABLE document_versions (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    document_id uuid NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
    version_number integer NOT NULL,
    storage_key text NOT NULL,
    original_filename text NOT NULL,
    content_type text NOT NULL,
    byte_size bigint NOT NULL,
    sha256 text NOT NULL,
    uploaded_by uuid NOT NULL REFERENCES users(id),
    scan_status text NOT NULL DEFAULT 'passed' CHECK (scan_status IN ('pending', 'passed', 'failed')),
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE(document_id, version_number)
);
CREATE INDEX document_versions_document_idx ON document_versions(document_id, version_number DESC);

CREATE TABLE audit_events (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    actor_id uuid REFERENCES users(id),
    action text NOT NULL,
    resource_type text NOT NULL,
    resource_id uuid,
    result text NOT NULL DEFAULT 'success',
    request_id text,
    metadata jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX audit_events_actor_idx ON audit_events(actor_id, created_at DESC);
CREATE INDEX audit_events_resource_idx ON audit_events(resource_type, resource_id, created_at DESC);

CREATE TABLE idempotency_keys (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    key text NOT NULL,
    request_hash text NOT NULL,
    response_status integer,
    response_body jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL,
    UNIQUE(user_id, key)
);

CREATE TABLE ai_profiles (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    provider text NOT NULL DEFAULT 'deepseek',
    model text NOT NULL DEFAULT 'deepseek-flash',
    base_url text NOT NULL DEFAULT 'https://api.deepseek.com',
    api_key_ciphertext bytea,
    api_key_key_version text,
    thinking_default text NOT NULL DEFAULT 'high',
    enabled boolean NOT NULL DEFAULT true,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE(user_id, provider)
);

CREATE TABLE ai_sessions (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    case_id uuid REFERENCES cases(id) ON DELETE SET NULL,
    title text,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX ai_sessions_user_idx ON ai_sessions(user_id, updated_at DESC);

CREATE TABLE ai_runs (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    session_id uuid NOT NULL REFERENCES ai_sessions(id) ON DELETE CASCADE,
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    case_id uuid REFERENCES cases(id) ON DELETE SET NULL,
    status text NOT NULL DEFAULT 'queued',
    provider text NOT NULL,
    model text NOT NULL,
    access_snapshot jsonb NOT NULL DEFAULT '{}'::jsonb,
    external_scope text NOT NULL DEFAULT 'none',
    created_at timestamptz NOT NULL DEFAULT now(),
    started_at timestamptz,
    completed_at timestamptz,
    error_code text,
    error_message text
);
CREATE INDEX ai_runs_user_idx ON ai_runs(user_id, created_at DESC);

CREATE TABLE ai_messages (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    run_id uuid NOT NULL REFERENCES ai_runs(id) ON DELETE CASCADE,
    session_id uuid NOT NULL REFERENCES ai_sessions(id) ON DELETE CASCADE,
    role text NOT NULL CHECK (role IN ('user', 'assistant', 'tool', 'system')),
    content text,
    reasoning_content text,
    citations jsonb NOT NULL DEFAULT '[]'::jsonb,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE ai_run_events (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    run_id uuid NOT NULL REFERENCES ai_runs(id) ON DELETE CASCADE,
    sequence integer NOT NULL,
    event_type text NOT NULL,
    data jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE(run_id, sequence)
);
CREATE INDEX ai_run_events_run_idx ON ai_run_events(run_id, sequence);

CREATE TABLE ai_write_proposals (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    run_id uuid REFERENCES ai_runs(id) ON DELETE SET NULL,
    case_id uuid REFERENCES cases(id) ON DELETE SET NULL,
    action text NOT NULL CHECK (action IN ('create_case', 'create_event', 'create_task')),
    payload jsonb NOT NULL,
    source_scope jsonb NOT NULL DEFAULT '{}'::jsonb,
    version integer NOT NULL DEFAULT 1,
    status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'confirmed', 'expired', 'rejected')),
    expires_at timestamptz NOT NULL,
    confirmed_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE mail_profiles (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    provider text NOT NULL CHECK (provider IN ('qq', '163', '126', 'yeah')),
    email text NOT NULL,
    imap_host text NOT NULL,
    imap_port integer NOT NULL DEFAULT 993,
    smtp_host text NOT NULL,
    smtp_port integer NOT NULL DEFAULT 465,
    credential_ciphertext bytea NOT NULL,
    credential_key_version text,
    enabled boolean NOT NULL DEFAULT true,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE(user_id, email)
);

CREATE TABLE jobs (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    kind text NOT NULL,
    owner_id uuid REFERENCES users(id) ON DELETE SET NULL,
    status text NOT NULL DEFAULT 'queued',
    payload jsonb NOT NULL DEFAULT '{}'::jsonb,
    attempts integer NOT NULL DEFAULT 0,
    available_at timestamptz NOT NULL DEFAULT now(),
    locked_at timestamptz,
    completed_at timestamptz,
    error_message text,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX jobs_claim_idx ON jobs(status, available_at);

-- +goose Down
DROP TABLE IF EXISTS jobs, mail_profiles, ai_write_proposals, ai_messages, ai_runs,
    ai_run_events, ai_sessions, ai_profiles, idempotency_keys, audit_events, document_versions,
    documents, tasks, calendar_events, case_transitions, case_representations,
    case_parties, case_proceedings, case_matters, case_collaborations, cases,
    clients, auth_sessions, invitations, users CASCADE;
DROP EXTENSION IF EXISTS pgcrypto;
DROP EXTENSION IF EXISTS pg_trgm;
