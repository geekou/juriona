-- +goose Up
-- Shared templates become administrator-owned catalog entries with no personal
-- owner. Preserve all existing shared rows as global templates.
UPDATE templates SET owner_id=NULL WHERE visibility='shared' AND owner_id IS NOT NULL;

-- +goose Down
-- Restore the first version's creator as the legacy owner where available.
UPDATE templates t SET owner_id=(
    SELECT v.created_by FROM template_versions v
    WHERE v.template_id=t.id AND v.created_by IS NOT NULL
    ORDER BY v.version_number,v.created_at LIMIT 1
)
WHERE t.visibility='shared' AND t.owner_id IS NULL;
