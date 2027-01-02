package httpapi

import (
	"context"
	"errors"
	"net/http"
	stdmail "net/mail"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type clientInput struct {
	Name       string `json:"name"`
	ClientType string `json:"clientType"`
	Phone      string `json:"phone"`
	Email      string `json:"email"`
	Address    string `json:"address"`
	Notes      string `json:"notes"`
}

type rowQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func (a *API) listClients(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	rows, err := a.DB.Query(r.Context(), `SELECT id,name,client_type,coalesce(phone,''),coalesce(email,''),coalesce(address,''),coalesce(notes,''),created_at,updated_at FROM clients WHERE owner_id=$1 AND deleted_at IS NULL AND ($2='' OR name ILIKE '%'||$2||'%' OR email ILIKE '%'||$2||'%' OR phone ILIKE '%'||$2||'%') ORDER BY updated_at DESC LIMIT 100`, user.ID, query)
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
	if err := decodeJSON(r, &input); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "name is required")
		return
	}
	if !input.validate(w, r) {
		return
	}
	id, err := insertClient(r.Context(), a.DB, user.ID, input)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "create", "client", &id, nil)
	writeJSON(w, http.StatusCreated, map[string]any{"id": id})
}

func (input *clientInput) validate(w http.ResponseWriter, r *http.Request) bool {
	input.Name = strings.TrimSpace(input.Name)
	if input.Name == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "name is required")
		return false
	}
	if input.ClientType == "" {
		input.ClientType = "individual"
	}
	input.Email = strings.TrimSpace(input.Email)
	if input.Email != "" {
		parsed, parseErr := stdmail.ParseAddress(input.Email)
		if parseErr != nil || parsed.Address != input.Email {
			writeError(w, r, http.StatusBadRequest, "INVALID_MAIL_ADDRESS", "email must be a single mailbox address")
			return false
		}
	}
	if input.ClientType != "individual" && input.ClientType != "company" && input.ClientType != "other" {
		writeError(w, r, http.StatusBadRequest, "INVALID_CLIENT_TYPE", "clientType is invalid")
		return false
	}
	return true
}

func insertClient(ctx context.Context, q rowQuerier, userID uuid.UUID, input clientInput) (uuid.UUID, error) {
	var id uuid.UUID
	err := q.QueryRow(ctx, `INSERT INTO clients(owner_id,name,client_type,phone,email,address,notes) VALUES($1,$2,$3,$4,$5,$6,$7) RETURNING id`, userID, input.Name, input.ClientType, input.Phone, input.Email, input.Address, input.Notes).Scan(&id)
	return id, err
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

func (a *API) listClientCases(w http.ResponseWriter, r *http.Request) {
	clientID, err := parseUUIDParam(r, "clientID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid client id")
		return
	}
	ctx := r.Context()
	user, _ := currentUser(ctx)
	var foundID uuid.UUID
	err = a.DB.QueryRow(ctx, `SELECT id FROM clients WHERE id=$1 AND owner_id=$2 AND deleted_at IS NULL`, clientID, user.ID).Scan(&foundID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "client not found")
		return
	}
	if err != nil {
		writeServerError(w, r, err)
		return
	}

	rows, err := a.DB.Query(ctx, `
		SELECT c.id,c.title,coalesce(c.cause,''),c.status,c.stage,c.business_type,
		       coalesce(c.case_number,''),coalesce(c.court_case_number,''),coalesce(c.court_name,''),c.updated_at,
		       coalesce(c.client_id=$1,false),coalesce(p.roles,ARRAY[]::text[])
		FROM cases c
		LEFT JOIN (
			SELECT case_id,array_agg(DISTINCT party_role ORDER BY party_role) AS roles
			FROM case_parties WHERE client_id=$1 GROUP BY case_id
		) p ON p.case_id=c.id
		WHERE c.deleted_at IS NULL AND (c.client_id=$1 OR p.case_id IS NOT NULL)
		  AND (c.owner_id=$2 OR EXISTS (
			  SELECT 1 FROM case_collaborations cc WHERE cc.case_id=c.id AND cc.user_id=$2 AND cc.revoked_at IS NULL
		  ))
		ORDER BY c.updated_at DESC,c.id`, clientID, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id uuid.UUID
		var title, cause, status, stage, businessType, caseNumber, courtCaseNumber, courtName string
		var updatedAt time.Time
		var isEngagementClient bool
		var partyRoles []string
		if err := rows.Scan(&id, &title, &cause, &status, &stage, &businessType, &caseNumber, &courtCaseNumber, &courtName, &updatedAt, &isEngagementClient, &partyRoles); err != nil {
			writeServerError(w, r, err)
			return
		}
		items = append(items, map[string]any{
			"id": id, "title": title, "cause": cause, "status": status, "stage": stage, "businessType": businessType,
			"caseNumber": caseNumber, "courtCaseNumber": courtCaseNumber, "courtName": courtName, "updatedAt": updatedAt.UTC(),
			"isEngagementClient": isEngagementClient, "partyRoles": partyRoles,
		})
	}
	if err := rows.Err(); err != nil {
		writeServerError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "total": len(items)})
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

func (a *API) deleteClient(w http.ResponseWriter, r *http.Request) {
	clientID, err := uuid.Parse(chi.URLParam(r, "clientID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid client id")
		return
	}
	user, _ := currentUser(r.Context())
	result, err := a.DB.Exec(r.Context(), `UPDATE clients SET deleted_at=now(),updated_at=now()
		WHERE id=$1 AND owner_id=$2 AND deleted_at IS NULL
		AND EXISTS (SELECT 1 FROM users WHERE id=$2 AND status='active')`, clientID, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if result.RowsAffected() == 0 {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "client not found")
		return
	}
	a.audit(r.Context(), &user.ID, "delete", "client", &clientID, nil)
	w.WriteHeader(http.StatusNoContent)
}
