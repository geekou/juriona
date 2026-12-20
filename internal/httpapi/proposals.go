package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

type writeProposalInput struct {
	Action      string         `json:"action"`
	CaseID      *uuid.UUID     `json:"caseId"`
	Payload     map[string]any `json:"payload"`
	SourceScope map[string]any `json:"sourceScope"`
}

func (a *API) createWriteProposal(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	var input writeProposalInput
	if err := decodeJSON(r, &input); err != nil || input.Action == "" || input.Payload == nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "action and payload are required")
		return
	}
	if input.Action != "create_case" && input.Action != "create_event" && input.Action != "create_task" {
		writeError(w, r, http.StatusBadRequest, "INVALID_ACTION", "unsupported proposal action")
		return
	}
	if input.CaseID != nil && !a.caseAccessForOwnerOrCollaborator(r, user.ID, *input.CaseID) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "case not found")
		return
	}
	if input.SourceScope == nil {
		input.SourceScope = map[string]any{"external": "none"}
	}
	var id uuid.UUID
	err := a.DB.QueryRow(r.Context(), `INSERT INTO ai_write_proposals(user_id,case_id,action,payload,source_scope,expires_at) VALUES($1,$2,$3,$4,$5,now()+interval '30 minutes') RETURNING id`, user.ID, input.CaseID, input.Action, mustJSON(input.Payload), mustJSON(input.SourceScope)).Scan(&id)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "create", "ai_write_proposal", &id, nil)
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "status": "pending", "action": input.Action, "payload": input.Payload, "expiresAt": time.Now().UTC().Add(30 * time.Minute)})
}

func (a *API) listWriteProposals(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	rows, err := a.DB.Query(r.Context(), `SELECT id,case_id,action,payload,source_scope,version,status,expires_at,confirmed_at,result_resource_type,result_resource_id FROM ai_write_proposals WHERE user_id=$1 ORDER BY created_at DESC LIMIT 100`, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id uuid.UUID
		var caseID, resultID *uuid.UUID
		var action, status, resultType string
		var payload, scope []byte
		var version int
		var expires, confirmed *time.Time
		if err := rows.Scan(&id, &caseID, &action, &payload, &scope, &version, &status, &expires, &confirmed, &resultType, &resultID); err != nil {
			writeServerError(w, r, err)
			return
		}
		items = append(items, map[string]any{"id": id, "caseId": caseID, "action": action, "payload": jsonRaw(payload), "sourceScope": jsonRaw(scope), "version": version, "status": status, "expiresAt": expires, "confirmedAt": confirmed, "resultResourceType": resultType, "resultResourceId": resultID})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *API) confirmWriteProposal(w http.ResponseWriter, r *http.Request) {
	proposalID, err := uuid.Parse(chi.URLParam(r, "proposalID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid proposal id")
		return
	}
	user, _ := currentUser(r.Context())
	var action string
	var payload []byte
	var caseID *uuid.UUID
	var version int
	var status string
	var input struct {
		Version int `json:"version"`
	}
	if err := decodeJSON(r, &input); err != nil {
		writeError(w, r, http.StatusConflict, "PROPOSAL_VERSION_CONFLICT", "proposal version changed")
		return
	}
	tx, err := a.DB.Begin(r.Context())
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	err = tx.QueryRow(r.Context(), `SELECT action,payload,case_id,version,status FROM ai_write_proposals WHERE id=$1 AND user_id=$2 AND expires_at>now() FOR UPDATE`, proposalID, user.ID).Scan(&action, &payload, &caseID, &version, &status)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "proposal not found or expired")
		return
	}
	if status != "pending" {
		writeError(w, r, http.StatusConflict, "PROPOSAL_NOT_PENDING", "proposal is not pending")
		return
	}
	if caseID != nil {
		var allowed bool
		if err := tx.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM cases WHERE id=$1 AND owner_id=$2 AND deleted_at IS NULL UNION ALL SELECT 1 FROM case_collaborations WHERE case_id=$1 AND user_id=$2 AND revoked_at IS NULL)`, *caseID, user.ID).Scan(&allowed); err != nil {
			writeServerError(w, r, err)
			return
		}
		if !allowed {
			writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "proposal not found")
			return
		}
	}
	if input.Version != version {
		writeError(w, r, http.StatusConflict, "PROPOSAL_VERSION_CONFLICT", "proposal version changed")
		return
	}
	var data map[string]any
	if err := json.Unmarshal(payload, &data); err != nil {
		writeError(w, r, http.StatusInternalServerError, "PROPOSAL_INVALID", "proposal payload is invalid")
		return
	}
	var resultType string
	var resultID uuid.UUID
	if action == "create_event" {
		var title string
		_ = jsonString(data, "title", &title)
		if title == "" {
			writeError(w, r, http.StatusBadRequest, "PROPOSAL_INVALID", "title is required")
			return
		}
		err = tx.QueryRow(r.Context(), `INSERT INTO calendar_events(owner_id,case_id,title,visibility,status) VALUES($1,$2,$3,'private','pending') RETURNING id`, user.ID, caseID, title).Scan(&resultID)
		resultType = "calendar_event"
	} else if action == "create_task" {
		var title string
		_ = jsonString(data, "title", &title)
		if title == "" {
			writeError(w, r, http.StatusBadRequest, "PROPOSAL_INVALID", "title is required")
			return
		}
		err = tx.QueryRow(r.Context(), `INSERT INTO tasks(owner_id,case_id,title,visibility,status) VALUES($1,$2,$3,'private','pending') RETURNING id`, user.ID, caseID, title).Scan(&resultID)
		resultType = "task"
	} else {
		var title string
		_ = jsonString(data, "title", &title)
		if title == "" {
			writeError(w, r, http.StatusBadRequest, "PROPOSAL_INVALID", "title is required")
			return
		}
		err = tx.QueryRow(r.Context(), `INSERT INTO cases(owner_id,title,business_type,stage) VALUES($1,$2,'consultation','intake') RETURNING id`, user.ID, title).Scan(&resultID)
		resultType = "case"
	}
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	result, err := tx.Exec(r.Context(), `UPDATE ai_write_proposals SET status='confirmed',confirmed_by=$1,confirmed_at=now(),result_resource_type=$2,result_resource_id=$3,updated_at=now() WHERE id=$4 AND status='pending'`, user.ID, resultType, resultID, proposalID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if result.RowsAffected() != 1 {
		writeError(w, r, http.StatusConflict, "PROPOSAL_NOT_PENDING", "proposal is not pending")
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "confirm", "ai_write_proposal", &proposalID, map[string]any{"result_type": resultType, "result_id": resultID})
	writeJSON(w, http.StatusCreated, map[string]any{"proposalId": proposalID, "resultResourceType": resultType, "resultResourceId": resultID})
}

func jsonString(data map[string]any, key string, out *string) error {
	if value, ok := data[key].(string); ok {
		*out = strings.TrimSpace(value)
	}
	return nil
}
func jsonRaw(data []byte) any {
	if len(data) == 0 {
		return map[string]any{}
	}
	return json.RawMessage(data)
}
func proposalHash(data []byte) string { sum := sha256.Sum256(data); return hex.EncodeToString(sum[:]) }
