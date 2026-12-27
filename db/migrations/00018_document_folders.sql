-- +goose Up
CREATE TABLE document_folders (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    case_id uuid NOT NULL REFERENCES cases(id) ON DELETE CASCADE,
    name text NOT NULL,
    UNIQUE (case_id, id),
    CONSTRAINT document_folders_case_name_key UNIQUE (case_id, name)
);

ALTER TABLE documents ADD COLUMN folder_id uuid;
ALTER TABLE documents ADD CONSTRAINT documents_folder_case_fk
    FOREIGN KEY (case_id, folder_id) REFERENCES document_folders(case_id, id);

-- +goose Down
ALTER TABLE documents DROP COLUMN folder_id;
DROP TABLE document_folders;
