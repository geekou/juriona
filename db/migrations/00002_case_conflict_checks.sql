-- +goose Up
CREATE TABLE case_conflict_checks (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    case_id uuid REFERENCES cases(id) ON DELETE SET NULL,
    checker_id uuid NOT NULL REFERENCES users(id),
    query_names jsonb NOT NULL,
    scope_description text NOT NULL,
    candidates jsonb NOT NULL DEFAULT '[]'::jsonb,
    disposition text NOT NULL DEFAULT 'pending' CHECK (disposition IN ('pending', 'cleared', 'blocked', 'needs_review')),
    disposition_note text,
    created_at timestamptz NOT NULL DEFAULT now(),
    confirmed_at timestamptz
);
CREATE INDEX case_conflict_checks_checker_idx ON case_conflict_checks(checker_id, created_at DESC);

-- +goose Down
DROP TABLE IF EXISTS case_conflict_checks;
