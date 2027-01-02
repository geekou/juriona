package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

// Only an explicit JSON null clears a date on PATCH. Omitted fields and
// legacy empty strings retain their previous no-op behavior.
type dateInput struct {
	value string
	clear bool
}

func (d *dateInput) UnmarshalJSON(data []byte) error {
	var value *string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	if value == nil {
		*d = dateInput{clear: true}
	} else {
		*d = dateInput{value: *value}
	}
	return nil
}

type plannerInput struct {
	CaseID      *uuid.UUID `json:"caseId"`
	Title       string     `json:"title"`
	Description string     `json:"description"`
	StartsAt    string     `json:"startsAt"`
	EndsAt      dateInput  `json:"endsAt"`
	DueDate     string     `json:"dueDate"`
	DueAt       dateInput  `json:"dueAt"`
	Visibility  string     `json:"visibility"`
	Status      string     `json:"status"`
}

func (a *API) listEvents(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	rows, err := a.DB.Query(r.Context(), `
		SELECT e.id,e.owner_id,e.case_id,e.title,coalesce(e.description,''),e.starts_at,e.ends_at,e.due_date,e.visibility,e.status,e.created_at,e.updated_at
		FROM calendar_events e LEFT JOIN case_collaborations cc ON cc.case_id=e.case_id AND cc.user_id=$1 AND cc.revoked_at IS NULL
		AND EXISTS(SELECT 1 FROM cases active_case WHERE active_case.id=e.case_id AND active_case.deleted_at IS NULL)
		WHERE (e.owner_id=$1 AND (e.case_id IS NULL OR EXISTS(SELECT 1 FROM cases c WHERE c.id=e.case_id AND c.deleted_at IS NULL))) OR (e.visibility='collaborative' AND (cc.user_id IS NOT NULL OR EXISTS(SELECT 1 FROM cases c WHERE c.id=e.case_id AND c.owner_id=$1 AND c.deleted_at IS NULL))) ORDER BY coalesce(e.due_date, e.starts_at::date), e.starts_at LIMIT 200`, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id, ownerID uuid.UUID
		var caseID *uuid.UUID
		var title, description, visibility, status string
		var startsAt, endsAt *time.Time
		var dueDate *time.Time
		var createdAt, updatedAt time.Time
		if err := rows.Scan(&id, &ownerID, &caseID, &title, &description, &startsAt, &endsAt, &dueDate, &visibility, &status, &createdAt, &updatedAt); err != nil {
			writeServerError(w, r, err)
			return
		}
		items = append(items, map[string]any{"id": id, "ownerId": ownerID, "caseId": caseID, "title": title, "description": description, "startsAt": startsAt, "endsAt": endsAt, "dueDate": dueDate, "visibility": visibility, "status": status, "createdAt": createdAt, "updatedAt": updatedAt})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *API) createEvent(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	var input plannerInput
	if err := decodeJSON(r, &input); err != nil || strings.TrimSpace(input.Title) == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "title is required")
		return
	}
	if input.Visibility == "" {
		input.Visibility = "private"
	}
	if input.Status == "" {
		input.Status = "pending"
	}
	if !validPlannerVisibility(input.Visibility) {
		writeError(w, r, http.StatusBadRequest, "INVALID_VISIBILITY", "visibility must be private or collaborative")
		return
	}
	if !validPlannerStatus(input.Status) {
		writeError(w, r, http.StatusBadRequest, "INVALID_STATUS", "status must be pending, completed or cancelled")
		return
	}
	if input.CaseID != nil && !a.caseAccessForOwnerOrCollaborator(r, user.ID, *input.CaseID) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "case not found")
		return
	}
	startsAt, err := parseTime(input.StartsAt)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_TIME", err.Error())
		return
	}
	endsAt, err := parseTime(input.EndsAt.value)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_TIME", err.Error())
		return
	}
	if startsAt != nil && endsAt != nil && endsAt.Before(*startsAt) {
		writeError(w, r, http.StatusBadRequest, "INVALID_TIME_RANGE", "endsAt must not be before startsAt")
		return
	}
	dueDate, err := parseDate(input.DueDate)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_DATE", err.Error())
		return
	}
	var id uuid.UUID
	err = a.DB.QueryRow(r.Context(), `INSERT INTO calendar_events(owner_id,case_id,title,description,starts_at,ends_at,due_date,visibility,status) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9) RETURNING id`, user.ID, input.CaseID, input.Title, input.Description, startsAt, endsAt, dueDate, input.Visibility, input.Status).Scan(&id)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "create", "calendar_event", &id, nil)
	writeJSON(w, http.StatusCreated, map[string]any{"id": id})
}

func (a *API) updateEvent(w http.ResponseWriter, r *http.Request) {
	eventID, err := uuid.Parse(chi.URLParam(r, "eventID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid event id")
		return
	}
	user, _ := currentUser(r.Context())
	var input plannerInput
	if err := decodeJSON(r, &input); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "invalid event body")
		return
	}
	var resourceOwner uuid.UUID
	var caseID *uuid.UUID
	var visibility string
	var currentStartsAt, currentEndsAt *time.Time
	if err := a.DB.QueryRow(r.Context(), `SELECT owner_id,case_id,visibility,starts_at,ends_at FROM calendar_events WHERE id=$1`, eventID).Scan(&resourceOwner, &caseID, &visibility, &currentStartsAt, &currentEndsAt); err != nil {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "event not found")
		return
	}
	if resourceOwner != user.ID {
		if caseID == nil || visibility != "collaborative" || !a.caseAccessForOwnerOrCollaborator(r, user.ID, *caseID) {
			writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "event not found")
			return
		}
	}
	if caseID != nil && !a.caseAccessForOwnerOrCollaborator(r, user.ID, *caseID) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "event not found")
		return
	}
	if input.Visibility != "" && !validPlannerVisibility(input.Visibility) {
		writeError(w, r, http.StatusBadRequest, "INVALID_VISIBILITY", "visibility must be private or collaborative")
		return
	}
	if input.Status != "" && !validPlannerStatus(input.Status) {
		writeError(w, r, http.StatusBadRequest, "INVALID_STATUS", "status must be pending, completed or cancelled")
		return
	}
	startsAt, err := parseTime(input.StartsAt)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_TIME", err.Error())
		return
	}
	endsAt, err := parseTime(input.EndsAt.value)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_TIME", err.Error())
		return
	}
	dueDate, err := parseDate(input.DueDate)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_DATE", err.Error())
		return
	}
	effectiveStartsAt, effectiveEndsAt := currentStartsAt, currentEndsAt
	if startsAt != nil {
		effectiveStartsAt = startsAt
	}
	if endsAt != nil || input.EndsAt.clear {
		effectiveEndsAt = endsAt
	}
	if effectiveStartsAt != nil && effectiveEndsAt != nil && effectiveEndsAt.Before(*effectiveStartsAt) {
		writeError(w, r, http.StatusBadRequest, "INVALID_TIME_RANGE", "endsAt must not be before startsAt")
		return
	}
	var result pgconn.CommandTag
	if resourceOwner == user.ID {
		result, err = a.DB.Exec(r.Context(), `UPDATE calendar_events SET title=COALESCE(NULLIF($1,''),title),description=COALESCE($2,description),starts_at=COALESCE($3,starts_at),
			ends_at=CASE WHEN $10 THEN NULL ELSE COALESCE($4,ends_at) END,
			due_date=COALESCE($5,due_date),visibility=COALESCE(NULLIF($6,''),visibility),status=COALESCE(NULLIF($7,''),status),updated_at=now() WHERE id=$8 AND owner_id=$9`,
			input.Title, nullableString(input.Description), startsAt, endsAt, dueDate, input.Visibility, input.Status, eventID, user.ID, input.EndsAt.clear)
	} else {
		result, err = a.DB.Exec(r.Context(), `UPDATE calendar_events SET title=COALESCE(NULLIF($1,''),title),description=COALESCE($2,description),starts_at=COALESCE($3,starts_at),
			ends_at=CASE WHEN $8 THEN NULL ELSE COALESCE($4,ends_at) END,
			due_date=COALESCE($5,due_date),status=COALESCE(NULLIF($6,''),status),updated_at=now() WHERE id=$7`,
			input.Title, nullableString(input.Description), startsAt, endsAt, dueDate, input.Status, eventID, input.EndsAt.clear)
	}
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if result.RowsAffected() == 0 {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "event not found")
		return
	}
	a.audit(r.Context(), &user.ID, "update", "calendar_event", &eventID, nil)
	writeJSON(w, http.StatusOK, map[string]any{"id": eventID})
}

func (a *API) deleteEvent(w http.ResponseWriter, r *http.Request) {
	eventID, err := uuid.Parse(chi.URLParam(r, "eventID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid event id")
		return
	}
	user, _ := currentUser(r.Context())
	result, err := a.DB.Exec(r.Context(), `DELETE FROM calendar_events e WHERE e.id=$1
		AND EXISTS (SELECT 1 FROM users WHERE id=$2 AND status='active')
		AND (
			(e.owner_id=$2 AND (e.case_id IS NULL OR EXISTS (
				SELECT 1 FROM cases c
				WHERE c.id=e.case_id AND c.deleted_at IS NULL
				AND ((c.owner_id=$2 AND EXISTS (SELECT 1 FROM users u WHERE u.id=$2 AND u.status='active')) OR EXISTS (
					SELECT 1 FROM case_collaborations cc JOIN users u ON u.id=cc.user_id AND u.status='active'
					WHERE cc.case_id=c.id AND cc.user_id=$2 AND cc.revoked_at IS NULL
				))
			)))
			OR (e.visibility='collaborative' AND e.case_id IS NOT NULL AND EXISTS (
				SELECT 1 FROM cases c
				WHERE c.id=e.case_id AND c.deleted_at IS NULL
				AND ((c.owner_id=$2 AND EXISTS (SELECT 1 FROM users u WHERE u.id=$2 AND u.status='active')) OR EXISTS (
					SELECT 1 FROM case_collaborations cc JOIN users u ON u.id=cc.user_id AND u.status='active'
					WHERE cc.case_id=c.id AND cc.user_id=$2 AND cc.revoked_at IS NULL
				))
			))
		)`, eventID, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if result.RowsAffected() == 0 {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "event not found")
		return
	}
	a.audit(r.Context(), &user.ID, "delete", "calendar_event", &eventID, nil)
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) listTasks(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	rows, err := a.DB.Query(r.Context(), `SELECT t.id,t.owner_id,t.case_id,t.title,coalesce(t.description,''),t.due_at,t.visibility,t.status,t.created_at,t.updated_at FROM tasks t LEFT JOIN case_collaborations cc ON cc.case_id=t.case_id AND cc.user_id=$1 AND cc.revoked_at IS NULL AND EXISTS(SELECT 1 FROM cases active_case WHERE active_case.id=t.case_id AND active_case.deleted_at IS NULL) WHERE (t.owner_id=$1 AND (t.case_id IS NULL OR EXISTS(SELECT 1 FROM cases c WHERE c.id=t.case_id AND c.deleted_at IS NULL))) OR (t.visibility='collaborative' AND (cc.user_id IS NOT NULL OR EXISTS(SELECT 1 FROM cases c WHERE c.id=t.case_id AND c.owner_id=$1 AND c.deleted_at IS NULL))) ORDER BY t.due_at NULLS LAST,t.created_at DESC LIMIT 200`, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id, ownerID uuid.UUID
		var caseID *uuid.UUID
		var title, description, visibility, status string
		var dueAt *time.Time
		var createdAt, updatedAt time.Time
		if err := rows.Scan(&id, &ownerID, &caseID, &title, &description, &dueAt, &visibility, &status, &createdAt, &updatedAt); err != nil {
			writeServerError(w, r, err)
			return
		}
		items = append(items, map[string]any{"id": id, "ownerId": ownerID, "caseId": caseID, "title": title, "description": description, "dueAt": dueAt, "visibility": visibility, "status": status, "createdAt": createdAt, "updatedAt": updatedAt})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *API) createTask(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	var input plannerInput
	if err := decodeJSON(r, &input); err != nil || strings.TrimSpace(input.Title) == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "title is required")
		return
	}
	if input.Visibility == "" {
		input.Visibility = "private"
	}
	if input.Status == "" {
		input.Status = "pending"
	}
	if !validPlannerVisibility(input.Visibility) {
		writeError(w, r, http.StatusBadRequest, "INVALID_VISIBILITY", "visibility must be private or collaborative")
		return
	}
	if !validPlannerStatus(input.Status) {
		writeError(w, r, http.StatusBadRequest, "INVALID_STATUS", "status must be pending, completed or cancelled")
		return
	}
	if input.CaseID != nil && !a.caseAccessForOwnerOrCollaborator(r, user.ID, *input.CaseID) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "case not found")
		return
	}
	dueAt, err := parseTime(input.DueAt.value)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_TIME", err.Error())
		return
	}
	var id uuid.UUID
	err = a.DB.QueryRow(r.Context(), `INSERT INTO tasks(owner_id,case_id,title,description,due_at,visibility,status) VALUES($1,$2,$3,$4,$5,$6,$7) RETURNING id`, user.ID, input.CaseID, input.Title, input.Description, dueAt, input.Visibility, input.Status).Scan(&id)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "create", "task", &id, nil)
	writeJSON(w, http.StatusCreated, map[string]any{"id": id})
}

func (a *API) updateTask(w http.ResponseWriter, r *http.Request) {
	taskID, err := uuid.Parse(chi.URLParam(r, "taskID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid task id")
		return
	}
	user, _ := currentUser(r.Context())
	var input plannerInput
	if err := decodeJSON(r, &input); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "invalid task body")
		return
	}
	var resourceOwner uuid.UUID
	var caseID *uuid.UUID
	var visibility string
	if err := a.DB.QueryRow(r.Context(), `SELECT owner_id,case_id,visibility FROM tasks WHERE id=$1`, taskID).Scan(&resourceOwner, &caseID, &visibility); err != nil {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "task not found")
		return
	}
	if resourceOwner != user.ID {
		if caseID == nil || visibility != "collaborative" || !a.caseAccessForOwnerOrCollaborator(r, user.ID, *caseID) {
			writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "task not found")
			return
		}
	}
	if caseID != nil && !a.caseAccessForOwnerOrCollaborator(r, user.ID, *caseID) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "task not found")
		return
	}
	if input.Visibility != "" && !validPlannerVisibility(input.Visibility) {
		writeError(w, r, http.StatusBadRequest, "INVALID_VISIBILITY", "visibility must be private or collaborative")
		return
	}
	if input.Status != "" && !validPlannerStatus(input.Status) {
		writeError(w, r, http.StatusBadRequest, "INVALID_STATUS", "status must be pending, completed or cancelled")
		return
	}
	dueAt, err := parseTime(input.DueAt.value)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_TIME", err.Error())
		return
	}
	var result pgconn.CommandTag
	if resourceOwner == user.ID {
		result, err = a.DB.Exec(r.Context(), `UPDATE tasks SET title=COALESCE(NULLIF($1,''),title),description=COALESCE($2,description),
			due_at=CASE WHEN $8 THEN NULL ELSE COALESCE($3,due_at) END,
			visibility=COALESCE(NULLIF($4,''),visibility),status=COALESCE(NULLIF($5,''),status),updated_at=now() WHERE id=$6 AND owner_id=$7`,
			input.Title, nullableString(input.Description), dueAt, input.Visibility, input.Status, taskID, user.ID, input.DueAt.clear)
	} else {
		result, err = a.DB.Exec(r.Context(), `UPDATE tasks SET title=COALESCE(NULLIF($1,''),title),description=COALESCE($2,description),
			due_at=CASE WHEN $6 THEN NULL ELSE COALESCE($3,due_at) END,
			status=COALESCE(NULLIF($4,''),status),updated_at=now() WHERE id=$5`,
			input.Title, nullableString(input.Description), dueAt, input.Status, taskID, input.DueAt.clear)
	}
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if result.RowsAffected() == 0 {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "task not found")
		return
	}
	a.audit(r.Context(), &user.ID, "update", "task", &taskID, nil)
	writeJSON(w, http.StatusOK, map[string]any{"id": taskID})
}

func (a *API) deleteTask(w http.ResponseWriter, r *http.Request) {
	taskID, err := uuid.Parse(chi.URLParam(r, "taskID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid task id")
		return
	}
	user, _ := currentUser(r.Context())
	result, err := a.DB.Exec(r.Context(), `DELETE FROM tasks t WHERE t.id=$1
		AND EXISTS (SELECT 1 FROM users WHERE id=$2 AND status='active')
		AND (
			(t.owner_id=$2 AND (t.case_id IS NULL OR EXISTS (
				SELECT 1 FROM cases c
				WHERE c.id=t.case_id AND c.deleted_at IS NULL
				AND ((c.owner_id=$2 AND EXISTS (SELECT 1 FROM users u WHERE u.id=$2 AND u.status='active')) OR EXISTS (
					SELECT 1 FROM case_collaborations cc JOIN users u ON u.id=cc.user_id AND u.status='active'
					WHERE cc.case_id=c.id AND cc.user_id=$2 AND cc.revoked_at IS NULL
				))
			)))
			OR (t.visibility='collaborative' AND t.case_id IS NOT NULL AND EXISTS (
				SELECT 1 FROM cases c
				WHERE c.id=t.case_id AND c.deleted_at IS NULL
				AND ((c.owner_id=$2 AND EXISTS (SELECT 1 FROM users u WHERE u.id=$2 AND u.status='active')) OR EXISTS (
					SELECT 1 FROM case_collaborations cc JOIN users u ON u.id=cc.user_id AND u.status='active'
					WHERE cc.case_id=c.id AND cc.user_id=$2 AND cc.revoked_at IS NULL
				))
			))
		)`, taskID, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if result.RowsAffected() == 0 {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "task not found")
		return
	}
	a.audit(r.Context(), &user.ID, "delete", "task", &taskID, nil)
	w.WriteHeader(http.StatusNoContent)
}

func parseDate(value string) (*time.Time, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	parsed, err := time.Parse("2006-01-02", value)
	if err != nil {
		return nil, fmt.Errorf("invalid YYYY-MM-DD date")
	}
	return &parsed, nil
}

func validPlannerVisibility(value string) bool {
	return value == "private" || value == "collaborative"
}

func validPlannerStatus(value string) bool {
	return value == "pending" || value == "completed" || value == "cancelled"
}

func (a *API) caseAccessForOwnerOrCollaborator(r *http.Request, userID, caseID uuid.UUID) bool {
	allowed, err := a.canAccessCase(r.Context(), userID, caseID)
	return err == nil && allowed
}
