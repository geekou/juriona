package httpapi

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

type matterInput struct {
	MatterType string    `json:"matterType"`
	Title      string    `json:"title"`
	Status     string    `json:"status"`
	DueDate    dateInput `json:"dueDate"`
}

func (a *API) listMatters(w http.ResponseWriter, r *http.Request) {
	caseID, err := parseUUIDParam(r, "caseID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid case id")
		return
	}
	if !a.caseAccessOrNotFound(w, r, caseID) {
		return
	}
	rows, err := a.DB.Query(r.Context(), `SELECT id,matter_type,status,title,coalesce(transcript,''),owner_id,due_date,created_at,updated_at FROM case_matters WHERE case_id=$1 ORDER BY due_date NULLS LAST,created_at`, caseID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id, ownerID uuid.UUID
		var matterType, status, title, transcript string
		var dueDate *time.Time
		var createdAt, updatedAt time.Time
		if err := rows.Scan(&id, &matterType, &status, &title, &transcript, &ownerID, &dueDate, &createdAt, &updatedAt); err != nil {
			writeServerError(w, r, err)
			return
		}
		items = append(items, map[string]any{"id": id, "matterType": matterType, "status": status, "title": title, "transcript": transcript, "ownerId": ownerID, "dueDate": dueDate, "createdAt": createdAt, "updatedAt": updatedAt})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *API) createMatter(w http.ResponseWriter, r *http.Request) {
	caseID, err := parseUUIDParam(r, "caseID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid case id")
		return
	}
	if !a.caseAccessOrNotFound(w, r, caseID) {
		return
	}
	user, _ := currentUser(r.Context())
	owner, err := a.isCaseOwner(r.Context(), user.ID, caseID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if !owner {
		writeError(w, r, http.StatusForbidden, "ACTION_FORBIDDEN", "only the case owner can update matters")
		return
	}
	var input matterInput
	if err := decodeJSON(r, &input); err != nil || strings.TrimSpace(input.Title) == "" || strings.TrimSpace(input.MatterType) == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "matterType and title are required")
		return
	}
	if input.Status == "" {
		input.Status = "pending"
	}
	if input.MatterType != "litigation" && input.MatterType != "consultation" && input.MatterType != "preservation" && input.MatterType != "filing" && input.MatterType != "other" {
		writeError(w, r, http.StatusBadRequest, "INVALID_MATTER_TYPE", "matterType is invalid")
		return
	}
	if input.Status != "pending" && input.Status != "completed" && input.Status != "cancelled" {
		writeError(w, r, http.StatusBadRequest, "INVALID_STATUS", "status must be pending, completed or cancelled")
		return
	}
	dueDate, err := parseDate(input.DueDate.value)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_DATE", err.Error())
		return
	}
	var id uuid.UUID
	err = a.DB.QueryRow(r.Context(), `INSERT INTO case_matters(case_id,matter_type,status,title,owner_id,due_date) VALUES($1,$2,$3,$4,$5,$6) RETURNING id`, caseID, input.MatterType, input.Status, input.Title, user.ID, dueDate).Scan(&id)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "create", "case_matter", &id, map[string]any{"case_id": caseID})
	writeJSON(w, http.StatusCreated, map[string]any{"id": id})
}

func (a *API) updateMatter(w http.ResponseWriter, r *http.Request) {
	caseID, err := parseUUIDParam(r, "caseID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid case id")
		return
	}
	if !a.caseAccessOrNotFound(w, r, caseID) {
		return
	}
	matterID, err := uuid.Parse(chi.URLParam(r, "matterID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid matter id")
		return
	}
	user, _ := currentUser(r.Context())
	owner, err := a.isCaseOwner(r.Context(), user.ID, caseID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if !owner {
		writeError(w, r, http.StatusForbidden, "ACTION_FORBIDDEN", "only the case owner can update matters")
		return
	}
	var input matterInput
	if err := decodeJSON(r, &input); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "invalid matter body")
		return
	}
	if input.MatterType != "" && input.MatterType != "litigation" && input.MatterType != "consultation" && input.MatterType != "preservation" && input.MatterType != "filing" && input.MatterType != "other" {
		writeError(w, r, http.StatusBadRequest, "INVALID_MATTER_TYPE", "matterType is invalid")
		return
	}
	if input.Status != "" && input.Status != "pending" && input.Status != "completed" && input.Status != "cancelled" {
		writeError(w, r, http.StatusBadRequest, "INVALID_STATUS", "status must be pending, completed or cancelled")
		return
	}
	dueDate, err := parseDate(input.DueDate.value)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_DATE", err.Error())
		return
	}
	result, err := a.DB.Exec(r.Context(), `UPDATE case_matters SET matter_type=COALESCE(NULLIF($1,''),matter_type),status=COALESCE(NULLIF($2,''),status),title=COALESCE(NULLIF($3,''),title),
		due_date=CASE WHEN $7 THEN NULL ELSE COALESCE($4,due_date) END,updated_at=now() WHERE id=$5 AND case_id=$6`,
		input.MatterType, input.Status, input.Title, dueDate, matterID, caseID, input.DueDate.clear)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if result.RowsAffected() == 0 {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "matter not found")
		return
	}
	a.audit(r.Context(), &user.ID, "update", "case_matter", &matterID, map[string]any{"case_id": caseID})
	writeJSON(w, http.StatusOK, map[string]any{"id": matterID})
}

func (a *API) printCase(w http.ResponseWriter, r *http.Request) {
	caseID, err := parseUUIDParam(r, "caseID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid case id")
		return
	}
	if !a.caseAccessOrNotFound(w, r, caseID) {
		return
	}
	user, _ := currentUser(r.Context())
	owner, err := a.isCaseOwner(r.Context(), user.ID, caseID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if !owner {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "case not found")
		return
	}
	var title, cause, businessType, stage, status, courtName string
	err = a.DB.QueryRow(r.Context(), `SELECT title,coalesce(cause,''),business_type,stage,status,coalesce(court_name,'') FROM cases WHERE id=$1 AND deleted_at IS NULL`, caseID).Scan(&title, &cause, &businessType, &stage, &status, &courtName)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "case not found")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("inline; filename*=UTF-8''case-%s.html", caseID))
	w.Header().Set("Cache-Control", "no-store")
	_, _ = fmt.Fprintf(w, `<!doctype html><html lang="zh-CN"><meta charset="utf-8"><title>%s</title><body><h1>%s</h1><p>案由：%s</p><p>业务类型：%s</p><p>办理阶段：%s</p><p>状态：%s</p><p>法院：%s</p><p>打印账号：%s</p></body></html>`, htmlEscape(title), htmlEscape(title), htmlEscape(cause), htmlEscape(businessType), htmlEscape(stage), htmlEscape(status), htmlEscape(courtName), htmlEscape(user.DisplayName))
	a.audit(r.Context(), &user.ID, "print", "case", &caseID, nil)
}

func htmlEscape(value string) string {
	value = strings.ReplaceAll(value, "&", "&amp;")
	value = strings.ReplaceAll(value, "<", "&lt;")
	value = strings.ReplaceAll(value, ">", "&gt;")
	value = strings.ReplaceAll(value, `"`, "&quot;")
	return strings.ReplaceAll(value, "'", "&#39;")
}

type conflictCheckInput struct {
	CaseID *uuid.UUID `json:"caseId"`
	Names  []string   `json:"names"`
}

func (a *API) createConflictCheck(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	var input conflictCheckInput
	if err := decodeJSON(r, &input); err != nil || len(input.Names) == 0 {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "names is required")
		return
	}
	cleanNames := make([]string, 0, len(input.Names))
	seenNames := make(map[string]struct{}, len(input.Names))
	for _, name := range input.Names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if _, ok := seenNames[name]; ok {
			continue
		}
		seenNames[name] = struct{}{}
		cleanNames = append(cleanNames, name)
	}
	if len(cleanNames) == 0 {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "names is required")
		return
	}
	input.Names = cleanNames
	if input.CaseID != nil && !a.caseAccessForOwnerOrCollaborator(r, user.ID, *input.CaseID) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "case not found")
		return
	}
	rows, err := a.DB.Query(r.Context(), `SELECT DISTINCT c.id,c.title,p.name,p.party_role,'case_party' FROM cases c JOIN case_parties p ON p.case_id=c.id WHERE c.deleted_at IS NULL AND (c.owner_id=$1 OR EXISTS(SELECT 1 FROM case_collaborations cc WHERE cc.case_id=c.id AND cc.user_id=$1 AND cc.revoked_at IS NULL)) AND ($3::uuid IS NULL OR c.id<>$3) AND EXISTS (SELECT 1 FROM jsonb_array_elements_text($2::jsonb) AS q(value) WHERE p.name ILIKE '%'||q.value||'%') ORDER BY c.title`, user.ID, mustJSON(input.Names), input.CaseID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	candidates := make([]map[string]any, 0)
	for rows.Next() {
		var caseID uuid.UUID
		var title, name, partyRole, matchType string
		if err := rows.Scan(&caseID, &title, &name, &partyRole, &matchType); err != nil {
			writeServerError(w, r, err)
			return
		}
		candidates = append(candidates, map[string]any{"caseId": caseID, "caseTitle": title, "matchedName": name, "partyRole": partyRole, "matchType": matchType})
	}
	var checkID uuid.UUID
	err = a.DB.QueryRow(r.Context(), `INSERT INTO case_conflict_checks(case_id,checker_id,query_names,scope_description,candidates) VALUES($1,$2,$3,$4,$5) RETURNING id`, input.CaseID, user.ID, mustJSON(input.Names), "仅匹配当前账号有权访问的案件及当事人；不包含其他账号的冲突库", mustJSON(candidates)).Scan(&checkID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "conflict_check", "case_conflict_check", &checkID, map[string]any{"case_id": input.CaseID, "candidate_count": len(candidates)})
	writeJSON(w, http.StatusCreated, map[string]any{"id": checkID, "scope": "仅匹配当前账号有权访问的案件及当事人", "candidates": candidates, "disposition": "pending"})
}
