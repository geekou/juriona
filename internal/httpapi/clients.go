package httpapi

import (
	"net/http"
	stdmail "net/mail"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

type clientInput struct {
	Name       string `json:"name"`
	ClientType string `json:"clientType"`
	Phone      string `json:"phone"`
	Email      string `json:"email"`
	Address    string `json:"address"`
	Notes      string `json:"notes"`
}

func (a *API) listClients(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	rows, err := a.DB.Query(r.Context(), `SELECT id,name,client_type,coalesce(phone,''),coalesce(email,''),coalesce(address,''),coalesce(notes,''),created_at,updated_at FROM clients WHERE owner_id=$1 AND deleted_at IS NULL ORDER BY updated_at DESC LIMIT 100`, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id uuid.UUID
		var name, clientType, phone, email, address, notes string
		var createdAt, updatedAt time.Time
		if err := rows.Scan(&id, &name, &clientType, &phone, &email, &address, &notes, &createdAt, &updatedAt); err != nil {
			writeServerError(w, r, err)
			return
		}
		items = append(items, map[string]any{"id": id, "name": name, "clientType": clientType, "phone": phone, "email": email, "address": address, "notes": notes, "createdAt": createdAt, "updatedAt": updatedAt})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "nextCursor": nil})
}

func (a *API) createClient(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	var input clientInput
	if err := decodeJSON(r, &input); err != nil || strings.TrimSpace(input.Name) == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "name is required")
		return
	}
	if input.ClientType == "" {
		input.ClientType = "individual"
	}
	input.Name = strings.TrimSpace(input.Name)
	input.Email = strings.TrimSpace(input.Email)
	if input.Email != "" {
		parsed, parseErr := stdmail.ParseAddress(input.Email)
		if parseErr != nil || parsed.Address != input.Email {
			writeError(w, r, http.StatusBadRequest, "INVALID_MAIL_ADDRESS", "email must be a single mailbox address")
			return
		}
	}
	if input.ClientType != "individual" && input.ClientType != "company" && input.ClientType != "other" {
		writeError(w, r, http.StatusBadRequest, "INVALID_CLIENT_TYPE", "clientType is invalid")
		return
	}
	var id uuid.UUID
	err := a.DB.QueryRow(r.Context(), `INSERT INTO clients(owner_id,name,client_type,phone,email,address,notes) VALUES($1,$2,$3,$4,$5,$6,$7) RETURNING id`, user.ID, strings.TrimSpace(input.Name), input.ClientType, input.Phone, input.Email, input.Address, input.Notes).Scan(&id)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "create", "client", &id, nil)
	writeJSON(w, http.StatusCreated, map[string]any{"id": id})
}

func (a *API) getClient(w http.ResponseWriter, r *http.Request) {
	clientID, err := uuid.Parse(chi.URLParam(r, "clientID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid client id")
		return
	}
	user, _ := currentUser(r.Context())
	var client map[string]any
	var name, clientType, phone, email, address, notes string
	var createdAt, updatedAt time.Time
	err = a.DB.QueryRow(r.Context(), `SELECT name,client_type,coalesce(phone,''),coalesce(email,''),coalesce(address,''),coalesce(notes,''),created_at,updated_at FROM clients WHERE id=$1 AND owner_id=$2 AND deleted_at IS NULL`, clientID, user.ID).Scan(&name, &clientType, &phone, &email, &address, &notes, &createdAt, &updatedAt)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "client not found")
		return
	}
	client = map[string]any{"id": clientID, "name": name, "clientType": clientType, "phone": phone, "email": email, "address": address, "notes": notes, "createdAt": createdAt, "updatedAt": updatedAt}
	writeJSON(w, http.StatusOK, client)
}

func (a *API) updateClient(w http.ResponseWriter, r *http.Request) {
	clientID, err := uuid.Parse(chi.URLParam(r, "clientID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid client id")
		return
	}
	user, _ := currentUser(r.Context())
	var input struct {
		Name       *string `json:"name"`
		ClientType *string `json:"clientType"`
		Phone      *string `json:"phone"`
		Email      *string `json:"email"`
		Address    *string `json:"address"`
		Notes      *string `json:"notes"`
	}
	if err := decodeJSON(r, &input); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "invalid client body")
		return
	}
	if input.Name != nil && strings.TrimSpace(*input.Name) == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "name cannot be empty")
		return
	}
	if input.ClientType != nil && (*input.ClientType != "individual" && *input.ClientType != "company" && *input.ClientType != "other") {
		writeError(w, r, http.StatusBadRequest, "INVALID_CLIENT_TYPE", "clientType is invalid")
		return
	}
	if input.Email != nil {
		*input.Email = strings.TrimSpace(*input.Email)
		if *input.Email != "" {
			parsed, parseErr := stdmail.ParseAddress(*input.Email)
			if parseErr != nil || parsed.Address != *input.Email {
				writeError(w, r, http.StatusBadRequest, "INVALID_MAIL_ADDRESS", "email must be a single mailbox address")
				return
			}
		}
	}
	result, err := a.DB.Exec(r.Context(), `UPDATE clients SET name=COALESCE($1,name),client_type=COALESCE($2,client_type),phone=CASE WHEN $3::text IS NULL THEN phone ELSE $3 END,email=CASE WHEN $4::text IS NULL THEN email ELSE $4 END,address=CASE WHEN $5::text IS NULL THEN address ELSE $5 END,notes=CASE WHEN $6::text IS NULL THEN notes ELSE $6 END,updated_at=now() WHERE id=$7 AND owner_id=$8 AND deleted_at IS NULL`, nullableTrimmed(input.Name), nullableTrimmed(input.ClientType), nullableTrimmed(input.Phone), nullableTrimmed(input.Email), nullableTrimmed(input.Address), nullableTrimmed(input.Notes), clientID, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if result.RowsAffected() == 0 {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "client not found")
		return
	}
	a.audit(r.Context(), &user.ID, "update", "client", &clientID, nil)
	a.getClient(w, r)
}
