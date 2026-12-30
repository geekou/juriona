-- +goose Up
ALTER TABLE legal_originals
    ADD COLUMN index_status text NOT NULL DEFAULT 'pending' CHECK (index_status IN ('pending','indexed','failed')),
    ADD COLUMN body_text text;
ALTER TABLE legal_articles ADD COLUMN position integer;
CREATE INDEX legal_articles_content_search_idx ON legal_articles USING gin (content gin_trgm_ops);
CREATE INDEX legal_originals_body_search_idx ON legal_originals USING gin (body_text gin_trgm_ops) WHERE body_text IS NOT NULL;

-- +goose Down
DROP INDEX legal_originals_body_search_idx;
DROP INDEX legal_articles_content_search_idx;
ALTER TABLE legal_articles DROP COLUMN position;
ALTER TABLE legal_originals DROP COLUMN body_text, DROP COLUMN index_status;
