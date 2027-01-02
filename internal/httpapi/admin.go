package httpapi

import (
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

func (a *API) getSecurityKeyInfo(w http.ResponseWriter, r *http.Request) {
	info, err := a.secretManager().Info(r.Context())
	if err != nil {
		writeError(w, r, http.StatusServiceUnavailable, "SECRET_MANAGER_UNAVAILABLE", "secret manager is unavailable")
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (a *API) rotateSecurityKey(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Confirmed bool `json:"confirmed"`
	}
	if err := decodeJSON(r, &input); err != nil || !input.Confirmed {
		writeError(w, r, http.StatusBadRequest, "CONFIRMATION_REQUIRED", "key rotation requires confirmed=true")
		return
	}
	user, _ := currentUser(r.Context())
	version, err := a.secretManager().Rotate(r.Context())
	if err != nil {
		writeError(w, r, http.StatusConflict, "KEY_ROTATION_UNAVAILABLE", err.Error())
		return
	}
	a.audit(r.Context(), &user.ID, "rotate", "encryption_key", &user.ID, map[string]any{"key_version": version})
	writeJSON(w, http.StatusAccepted, map[string]any{"status": "rotated", "keyVersion": version})
}

func (a *API) createInvitation(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	var input *struct{}
	if err := decodeJSON(r, &input); (err != nil && err != io.EOF) || (err == nil && input == nil) {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "send an empty body or an empty JSON object")
		return
	}
	token, err := newToken()
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	expiresAt := time.Now().UTC().Add(a.Config.InvitationTTL)
	var id uuid.UUID
	err = a.DB.QueryRow(r.Context(), `INSERT INTO invitations(token_hash,invited_by,expires_at) VALUES($1,$2,$3) RETURNING id`, tokenHash(token), user.ID, expiresAt).Scan(&id)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "create", "invitation", &id, nil)
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "token": token, "expiresAt": expiresAt})
}

func (a *API) listUsers(w http.ResponseWriter, r *http.Request) {
	rows, err := a.DB.Query(r.Context(), `SELECT `+userColumns+`, u.created_at,u.updated_at FROM users u ORDER BY u.created_at DESC LIMIT 200`)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var user User
		var createdAt, updatedAt time.Time
		if err := rows.Scan(append(user.scanTargets(), &createdAt, &updatedAt)...); err != nil {
			writeServerError(w, r, err)
			return
		}
		items = append(items, map[string]any{"id": user.ID, "email": nullableString(user.Email), "phone": nullableString(user.Phone), "username": nullableString(user.Username), "displayName": user.DisplayName, "role": user.Role, "status": user.Status, "isAdmin": user.IsAdmin, "createdAt": createdAt, "updatedAt": updatedAt})
	}
	if err := rows.Err(); err != nil {
		writeServerError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *API) updateUserStatus(w http.ResponseWriter, r *http.Request) {
	targetID, err := uuid.Parse(chi.URLParam(r, "userID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid user id")
		return
	}
	actor, _ := currentUser(r.Context())
	var input struct {
		Status string `json:"status"`
	}
	if err := decodeJSON(r, &input); err != nil || (input.Status != "active" && input.Status != "disabled") {
		writeError(w, r, http.StatusBadRequest, "INVALID_STATUS", "status must be active or disabled")
		return
	}
	tx, err := a.DB.Begin(r.Context())
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	if _, err := tx.Exec(r.Context(), `SELECT pg_advisory_xact_lock(hashtextextended('juriona.active-admins', 0))`); err != nil {
		writeServerError(w, r, err)
		return
	}
	var isAdmin bool
	var currentStatus string
	if err := tx.QueryRow(r.Context(), `SELECT is_admin,status FROM users WHERE id=$1 FOR UPDATE`, targetID).Scan(&isAdmin, &currentStatus); err != nil {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "user not found")
		return
	}
	if input.Status == "disabled" && isAdmin && currentStatus == "active" {
		var activeAdmins int
		if err := tx.QueryRow(r.Context(), `SELECT count(*) FROM users WHERE is_admin AND status='active'`).Scan(&activeAdmins); err != nil {
			writeServerError(w, r, err)
			return
		}
		if activeAdmins <= 1 {
			writeError(w, r, http.StatusConflict, "LAST_ADMIN", "the last active administrator cannot be disabled")
			return
		}
	}
	result, err := tx.Exec(r.Context(), `UPDATE users SET status=$1,updated_at=now() WHERE id=$2`, input.Status, targetID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if result.RowsAffected() == 0 {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "user not found")
		return
	}
	if input.Status == "disabled" && currentStatus != "disabled" {
		if _, err := tx.Exec(r.Context(), `UPDATE auth_sessions SET revoked_at=now() WHERE user_id=$1`, targetID); err != nil {
			writeServerError(w, r, err)
			return
		}
		_, _ = tx.Exec(r.Context(), `UPDATE ai_runs SET status='failed',completed_at=now(),error_code='ACCOUNT_DISABLED',error_message='the account is disabled' WHERE user_id=$1 AND status IN ('queued','running')`, targetID)
		_, _ = tx.Exec(r.Context(), `UPDATE transcriptions SET status='failed',error_message='the account is disabled',updated_at=now() WHERE owner_id=$1 AND status IN ('queued','running')`, targetID)
		_, _ = tx.Exec(r.Context(), `UPDATE document_ai_jobs SET status='failed',error_message='the account is disabled',completed_at=now() WHERE owner_id=$1 AND status IN ('queued','running')`, targetID)
		_, _ = tx.Exec(r.Context(), `UPDATE jobs SET status='failed',error_message='the account is disabled',completed_at=now() WHERE owner_id=$1 AND status IN ('queued','running')`, targetID)
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &actor.ID, "update_status", "user", &targetID, map[string]any{"status": input.Status})
	writeJSON(w, http.StatusOK, map[string]any{"id": targetID, "status": input.Status})
}

func (a *API) listAuditEvents(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	query := `SELECT id,actor_id,action,resource_type,resource_id,result,request_id,created_at FROM audit_events WHERE actor_id=$1 ORDER BY created_at DESC LIMIT 200`
	args := []any{user.ID}
	if user.IsAdmin {
		query = `SELECT id,actor_id,action,resource_type,resource_id,result,request_id,created_at FROM audit_events ORDER BY created_at DESC LIMIT 500`
		args = nil
	}
	rows, err := a.DB.Query(r.Context(), query, args...)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id uuid.UUID
		var actorID *uuid.UUID
		var resourceID *uuid.UUID
		var action, resourceType, result string
		var requestID *string
		var createdAt time.Time
		if err := rows.Scan(&id, &actorID, &action, &resourceType, &resourceID, &result, &requestID, &createdAt); err != nil {
			writeServerError(w, r, err)
			return
		}
		items = append(items, map[string]any{"id": id, "actorId": actorID, "action": action, "resourceType": resourceType, "resourceId": resourceID, "result": result, "requestId": requestID, "createdAt": createdAt})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *API) dashboard(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	var cases, tasks, events int
	if err := a.DB.QueryRow(r.Context(), `SELECT count(*) FROM cases c LEFT JOIN case_collaborations cc ON cc.case_id=c.id AND cc.user_id=$1 AND cc.revoked_at IS NULL WHERE c.deleted_at IS NULL AND (c.owner_id=$1 OR cc.user_id IS NOT NULL) AND c.status='active'`, user.ID).Scan(&cases); err != nil {
		writeServerError(w, r, err)
		return
	}
	if err := a.DB.QueryRow(r.Context(), `SELECT count(*) FROM tasks t LEFT JOIN case_collaborations cc ON cc.case_id=t.case_id AND cc.user_id=$1 AND cc.revoked_at IS NULL AND EXISTS(SELECT 1 FROM cases active_case WHERE active_case.id=t.case_id AND active_case.deleted_at IS NULL) WHERE ((t.owner_id=$1 AND (t.case_id IS NULL OR EXISTS(SELECT 1 FROM cases c WHERE c.id=t.case_id AND c.deleted_at IS NULL))) OR (t.visibility='collaborative' AND (cc.user_id IS NOT NULL OR EXISTS(SELECT 1 FROM cases c WHERE c.id=t.case_id AND c.owner_id=$1 AND c.deleted_at IS NULL)))) AND t.status='pending'`, user.ID).Scan(&tasks); err != nil {
		writeServerError(w, r, err)
		return
	}
	if err := a.DB.QueryRow(r.Context(), `SELECT count(*) FROM calendar_events e LEFT JOIN case_collaborations cc ON cc.case_id=e.case_id AND cc.user_id=$1 AND cc.revoked_at IS NULL AND EXISTS(SELECT 1 FROM cases active_case WHERE active_case.id=e.case_id AND active_case.deleted_at IS NULL) WHERE ((e.owner_id=$1 AND (e.case_id IS NULL OR EXISTS(SELECT 1 FROM cases c WHERE c.id=e.case_id AND c.deleted_at IS NULL))) OR (e.visibility='collaborative' AND (cc.user_id IS NOT NULL OR EXISTS(SELECT 1 FROM cases c WHERE c.id=e.case_id AND c.owner_id=$1 AND c.deleted_at IS NULL)))) AND e.status='pending'`, user.ID).Scan(&events); err != nil {
		writeServerError(w, r, err)
		return
	}
	rows, err := a.DB.Query(r.Context(), `
		SELECT c.id,c.title,c.hearing_at,coalesce(c.court_name,''),coalesce(c.court_case_number,''),coalesce(c.court_division,'')
		FROM cases c
		WHERE c.deleted_at IS NULL AND c.status='active'
		  AND c.hearing_at >= now() AND c.hearing_at <= now() + interval '168 hours'
		  AND (c.owner_id=$1 OR EXISTS (
			  SELECT 1 FROM case_collaborations cc WHERE cc.case_id=c.id AND cc.user_id=$1 AND cc.revoked_at IS NULL
		  ))
		ORDER BY c.hearing_at,c.id`, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	hearings := make([]map[string]any, 0)
	for rows.Next() {
		var caseID uuid.UUID
		var title, courtName, courtCaseNumber, courtDivision string
		var hearingAt time.Time
		if err := rows.Scan(&caseID, &title, &hearingAt, &courtName, &courtCaseNumber, &courtDivision); err != nil {
			writeServerError(w, r, err)
			return
		}
		hearings = append(hearings, map[string]any{
			"caseId": caseID, "title": title, "hearingAt": hearingAt.UTC(),
			"courtName": courtName, "courtCaseNumber": courtCaseNumber, "courtDivision": courtDivision,
		})
	}
	if err := rows.Err(); err != nil {
		writeServerError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"activeCases": cases, "pendingTasks": tasks, "pendingEvents": events, "upcomingHearings": hearings,
	})
}

func (a *API) search(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if query == "" {
		writeJSON(w, http.StatusOK, map[string]any{"items": []any{}, "total": 0})
		return
	}
	rows, err := a.DB.Query(r.Context(), `
		SELECT id, 'case' AS resource_type, title AS headline, coalesce(cause,'') AS summary, updated_at
		FROM cases WHERE deleted_at IS NULL AND (owner_id=$1 OR EXISTS(SELECT 1 FROM case_collaborations WHERE case_id=cases.id AND user_id=$1 AND revoked_at IS NULL)) AND (title ILIKE '%'||$2||'%' OR cause ILIKE '%'||$2||'%' OR case_number ILIKE '%'||$2||'%' OR court_case_number ILIKE '%'||$2||'%')
		UNION ALL
		SELECT id, 'client', name, coalesce(email,''), updated_at FROM clients WHERE owner_id=$1 AND deleted_at IS NULL AND (name ILIKE '%'||$2||'%' OR email ILIKE '%'||$2||'%')
		ORDER BY updated_at DESC LIMIT 100`, user.ID, query)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id uuid.UUID
		var resourceType, headline, summary string
		var updatedAt time.Time
		if err := rows.Scan(&id, &resourceType, &headline, &summary, &updatedAt); err != nil {
			writeServerError(w, r, err)
			return
		}
		items = append(items, map[string]any{"id": id, "resourceType": resourceType, "headline": headline, "summary": summary, "updatedAt": updatedAt})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "total": len(items)})
}
