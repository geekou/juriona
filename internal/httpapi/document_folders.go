package httpapi

import (
	"errors"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

type documentFolder struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
}

func (a *API) listDocumentFolders(w http.ResponseWriter, r *http.Request) {
	caseID, err := parseUUIDParam(r, "caseID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid case id")
		return
	}
	if !a.caseAccessOrNotFound(w, r, caseID) {
		return
	}
	rows, err := a.DB.Query(r.Context(), `SELECT id,name FROM document_folders WHERE case_id=$1 ORDER BY name,id`, caseID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := []documentFolder{}
	for rows.Next() {
		var folder documentFolder
		if err := rows.Scan(&folder.ID, &folder.Name); err != nil {
			writeServerError(w, r, err)
			return
		}
		items = append(items, folder)
	}
	if err := rows.Err(); err != nil {
		writeServerError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *API) createDocumentFolder(w http.ResponseWriter, r *http.Request) {
	caseID, err := parseUUIDParam(r, "caseID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid case id")
		return
	}
	if !a.caseAccessOrNotFound(w, r, caseID) {
		return
	}
	var input struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(r, &input); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "invalid folder body")
		return
	}
	folder := documentFolder{Name: strings.TrimSpace(input.Name)}
	if folder.Name == "" || folder.Name == "." || folder.Name == ".." || utf8.RuneCountInString(folder.Name) > 120 || strings.ContainsAny(folder.Name, `/\`) || strings.IndexFunc(folder.Name, unicode.IsControl) >= 0 {
		writeError(w, r, http.StatusBadRequest, "INVALID_DOCUMENT_FOLDER_NAME", "invalid document folder name")
		return
	}
	err = a.DB.QueryRow(r.Context(), `INSERT INTO document_folders(case_id,name) VALUES($1,$2) RETURNING id`, caseID, folder.Name).Scan(&folder.ID)
	var dbErr *pgconn.PgError
	switch {
	case errors.As(err, &dbErr) && dbErr.ConstraintName == "document_folders_case_name_key":
		writeError(w, r, http.StatusConflict, "DOCUMENT_FOLDER_EXISTS", "a folder with that name already exists")
	case err != nil:
		writeServerError(w, r, err)
	default:
		user, _ := currentUser(r.Context())
		a.audit(r.Context(), &user.ID, "create", "document_folder", &folder.ID, map[string]any{"case_id": caseID})
		writeJSON(w, http.StatusCreated, folder)
	}
}
