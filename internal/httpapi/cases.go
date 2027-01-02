package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type caseInput struct {
	caseIntakeFields
	Title        string             `json:"title"`
	Cause        string             `json:"cause"`
	BusinessType string             `json:"businessType"`
	Stage        string             `json:"stage"`
	CourtName    string             `json:"courtName"`
	PrivateNotes string             `json:"privateNotes"`
	Parties      []intakePartyInput `json:"parties"`
}

type caseUpdateInput struct {
	caseIntakeFields
	Title        *string `json:"title"`
	Cause        *string `json:"cause"`
	BusinessType *string `json:"businessType"`
	Stage        *string `json:"stage"`
	CourtName    *string `json:"courtName"`
	PrivateNotes *string `json:"privateNotes"`
}

func (a *API) listCases(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	rows, err := a.DB.Query(r.Context(), `
		SELECT c.id, c.owner_id, c.title, coalesce(c.cause,''), c.business_type, c.stage,
		       coalesce(c.case_number,''), coalesce(c.court_case_number,''), coalesce(c.case_category,''), coalesce(c.proceeding_type,''),
		c.status, coalesce(c.court_name,''), c.created_at, c.updated_at, c.closed_at,
		(c.owner_id = $1) AS is_owner
		FROM cases c
		LEFT JOIN case_collaborations cc ON cc.case_id = c.id AND cc.user_id = $1 AND cc.revoked_at IS NULL
		WHERE c.deleted_at IS NULL AND (c.owner_id = $1 OR cc.user_id IS NOT NULL)
		AND ($2 = '' OR c.status = $2)
		AND ($3 = '' OR (c.title || ' ' || coalesce(c.cause,'')) ILIKE '%' || $3 || '%'
		     OR c.case_number ILIKE '%' || $3 || '%' OR c.court_case_number ILIKE '%' || $3 || '%')
		ORDER BY c.updated_at DESC LIMIT 100`, user.ID, status, query)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	result := make([]map[string]any, 0)
	for rows.Next() {
		var id, ownerID uuid.UUID
		var title, cause, businessType, stage, caseStatus, courtName string
		var caseNumber, courtCaseNumber, category, proceeding string
		var createdAt, updatedAt time.Time
		var closedAt *time.Time
		var owner bool
		if err := rows.Scan(&id, &ownerID, &title, &cause, &businessType, &stage, &caseNumber, &courtCaseNumber, &category, &proceeding, &caseStatus, &courtName, &createdAt, &updatedAt, &closedAt, &owner); err != nil {
			writeServerError(w, r, err)
			return
		}
		result = append(result, map[string]any{
			"id": id, "ownerId": ownerID, "title": title, "cause": cause,
			"businessType": businessType, "stage": stage, "status": caseStatus,
			"caseNumber": caseNumber, "courtCaseNumber": courtCaseNumber, "caseCategory": category, "proceedingType": proceeding,
			"courtName": courtName, "createdAt": createdAt, "updatedAt": updatedAt,
			"isOwner": owner, "closedAt": closedAt,
		})
	}
	if err := rows.Err(); err != nil {
		writeServerError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": result, "nextCursor": nil})
}

func (a *API) createCase(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	var input caseInput
	if err := decodeJSON(r, &input); err != nil || strings.TrimSpace(input.Title) == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "title is required")
		return
	}
	if input.BusinessType == "" {
		input.BusinessType = "consultation"
	}
	if !validCaseBusinessType(input.BusinessType) {
		writeError(w, r, http.StatusBadRequest, "INVALID_BUSINESS_TYPE", "businessType is invalid")
		return
	}
	if input.Stage == "" {
		input.Stage = "intake"
	}
	if !validCaseStage(input.Stage) {
		writeError(w, r, http.StatusBadRequest, "INVALID_STAGE", "stage is invalid")
		return
	}
	args, selectedClient, ok := input.args(w, r)
	if !ok {
		return
	}
	for _, party := range input.Parties {
		if strings.TrimSpace(party.Name) == "" || strings.TrimSpace(party.PartyRole) == "" {
			writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "each party requires name and partyRole")
			return
		}
		if party.UseCaseClient && (party.ClientID != nil || (selectedClient == nil && input.NewClient == nil)) {
			writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "useCaseClient requires a case client and cannot be combined with party clientId")
			return
		}
	}
	ctx := r.Context()
	tx, err := a.DB.Begin(ctx)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(ctx)
	clientID, ok := resolveCaseClient(w, r, tx, user.ID, selectedClient, input.NewClient)
	if !ok {
		return
	}
	args["owner"], args["title"], args["cause"] = user.ID, strings.TrimSpace(input.Title), input.Cause
	args["business"], args["stage"], args["court_name"], args["notes"] = input.BusinessType, input.Stage, input.CourtName, input.PrivateNotes
	args["client_id"] = clientID
	id, err := insertCase(ctx, tx, args)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	partyIDs := make([]uuid.UUID, 0, len(input.Parties))
	for _, party := range input.Parties {
		if party.UseCaseClient {
			party.ClientID = clientID
		} else if party.ClientID != nil && !requireOwnedCaseClient(w, r, tx, user.ID, *party.ClientID) {
			return
		}
		partyID, err := insertCaseParty(ctx, tx, id, party.partyInput)
		if err != nil {
			writeServerError(w, r, err)
			return
		}
		partyIDs = append(partyIDs, partyID)
	}
	if err := tx.Commit(ctx); err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "create", "case", &id, nil)
	if input.NewClient != nil {
		a.audit(ctx, &user.ID, "create", "client", clientID, nil)
	}
	for _, partyID := range partyIDs {
		a.audit(ctx, &user.ID, "create", "case_party", &partyID, map[string]any{"case_id": id})
	}
	result := map[string]any{"id": id}
	if clientID != nil {
		result["clientId"] = clientID
	}
	if len(partyIDs) > 0 {
		result["partyIds"] = partyIDs
	}
	writeJSON(w, http.StatusCreated, result)
}

func (a *API) getCase(w http.ResponseWriter, r *http.Request) {
	caseID, err := parseUUIDParam(r, "caseID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid case id")
		return
	}
	if !a.caseAccessOrNotFound(w, r, caseID) {
		return
	}
	user, _ := currentUser(r.Context())
	var item map[string]any
	var ownerID uuid.UUID
	var title, cause, businessType, stage, status, courtName, privateNotes string
	var createdAt, updatedAt time.Time
	var hearingAt, closedAt *time.Time
	var clientID *uuid.UUID
	var details []byte
	err = a.DB.QueryRow(r.Context(), `SELECT c.owner_id,c.title,coalesce(c.cause,''),c.business_type,c.stage,c.status,
		coalesce(c.court_name,''),coalesce(c.private_notes,''),c.created_at,c.updated_at,cl.id,c.hearing_at,c.closed_at,
		jsonb_build_object(
			'caseNumber',coalesce(c.case_number,''),'courtCaseNumber',coalesce(c.court_case_number,''),
			'caseCategory',coalesce(c.case_category,''),'proceedingType',coalesce(c.proceeding_type,''),
			'engagementDate',c.engagement_date,'representationSide',coalesce(c.representation_side,''),
			'representationAuthority',coalesce(c.representation_authority,''),
			'courtDivision',coalesce(c.court_division,''),'courtAddress',coalesce(c.court_address,''),
			'judgeName',coalesce(c.judge_name,''),'judgePhone',coalesce(c.judge_phone,''),
			'clerkName',coalesce(c.clerk_name,''),'clerkPhone',coalesce(c.clerk_phone,''),
			'intakeDate',c.intake_date,'filingDate',c.filing_date,'limitationDate',c.limitation_date,
			'facts',coalesce(c.facts,''),'claims',coalesce(c.claims,''),'disputeIssues',coalesce(c.dispute_issues,''),
			'opposingLawyerName',coalesce(c.opposing_lawyer_name,''),'opposingLawFirm',coalesce(c.opposing_law_firm,''),
			'opposingLawyerPhone',coalesce(c.opposing_lawyer_phone,'')
		)
		FROM cases c LEFT JOIN clients cl ON cl.id=c.client_id AND cl.owner_id=$2 AND cl.deleted_at IS NULL
		WHERE c.id=$1 AND c.deleted_at IS NULL`, caseID, user.ID).
		Scan(&ownerID, &title, &cause, &businessType, &stage, &status, &courtName, &privateNotes, &createdAt, &updatedAt, &clientID, &hearingAt, &closedAt, &details)
	if err == pgx.ErrNoRows {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "case not found")
		return
	}
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	item = map[string]any{"id": caseID, "ownerId": ownerID, "title": title, "cause": cause, "businessType": businessType, "stage": stage, "status": status, "courtName": courtName, "createdAt": createdAt, "updatedAt": updatedAt, "hearingAt": nil, "closedAt": closedAt}
	if err := json.Unmarshal(details, &item); err != nil {
		writeServerError(w, r, err)
		return
	}
	if hearingAt != nil {
		item["hearingAt"] = hearingAt.UTC()
	}
	if ownerID == user.ID {
		item["privateNotes"] = privateNotes
		item["clientId"] = clientID
	}
	writeJSON(w, http.StatusOK, item)
}

func (a *API) updateCase(w http.ResponseWriter, r *http.Request) {
	caseID, err := parseUUIDParam(r, "caseID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid case id")
		return
	}
	if !a.caseAccessOrNotFound(w, r, caseID) {
		return
	}
	user, _ := currentUser(r.Context())
	var input caseUpdateInput
	if err := decodeJSON(r, &input); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "invalid case body")
		return
	}
	if input.Title != nil && strings.TrimSpace(*input.Title) == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "title cannot be empty")
		return
	}
	owner, err := a.isCaseOwner(r.Context(), user.ID, caseID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if !owner && input.PrivateNotes != nil {
		writeError(w, r, http.StatusForbidden, "ACTION_FORBIDDEN", "private notes are only available to the owner")
		return
	}
	if !owner {
		writeError(w, r, http.StatusForbidden, "ACTION_FORBIDDEN", "only the case owner can update case details")
		return
	}
	if input.BusinessType != nil && !validCaseBusinessType(*input.BusinessType) {
		writeError(w, r, http.StatusBadRequest, "INVALID_BUSINESS_TYPE", "businessType is invalid")
		return
	}
	if input.Stage != nil && !validCaseStage(*input.Stage) {
		writeError(w, r, http.StatusBadRequest, "INVALID_STAGE", "stage is invalid")
		return
	}
	args, selectedClient, ok := input.args(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	tx, err := a.DB.Begin(ctx)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(ctx)
	clientID, ok := resolveCaseClient(w, r, tx, user.ID, selectedClient, input.NewClient)
	if !ok {
		return
	}
	args["case_id"], args["owner"], args["client_id"] = caseID, user.ID, clientID
	args["title"], args["cause"], args["business"] = nullableTrimmed(input.Title), nullableTrimmed(input.Cause), nullableTrimmed(input.BusinessType)
	args["stage"], args["court_name"], args["notes"] = nullableTrimmed(input.Stage), nullableTrimmed(input.CourtName), nullableTrimmed(input.PrivateNotes)
	result, err := tx.Exec(ctx, `UPDATE cases SET
		title=COALESCE(@title,title), cause=COALESCE(@cause,cause), business_type=COALESCE(@business,business_type),
		stage=COALESCE(@stage,stage), court_name=COALESCE(@court_name,court_name), private_notes=COALESCE(@notes,private_notes),
		case_number=COALESCE(@case_number,case_number), court_case_number=COALESCE(@court_case_number,court_case_number),
		case_category=COALESCE(@category,case_category), proceeding_type=COALESCE(@proceeding,proceeding_type),
		client_id=CASE WHEN @set_client THEN @client_id ELSE client_id END,
		engagement_date=CASE WHEN @clear_engagement_date THEN NULL ELSE COALESCE(@engagement_date,engagement_date) END,
		representation_side=COALESCE(@side,representation_side), representation_authority=COALESCE(@authority,representation_authority),
		court_division=COALESCE(@division,court_division), court_address=COALESCE(@court_address,court_address),
		judge_name=COALESCE(@judge_name,judge_name), judge_phone=COALESCE(@judge_phone,judge_phone),
		clerk_name=COALESCE(@clerk_name,clerk_name), clerk_phone=COALESCE(@clerk_phone,clerk_phone),
		intake_date=CASE WHEN @clear_intake_date THEN NULL ELSE COALESCE(@intake_date,intake_date) END,
		filing_date=CASE WHEN @clear_filing_date THEN NULL ELSE COALESCE(@filing_date,filing_date) END,
		hearing_at=CASE WHEN @clear_hearing_at THEN NULL ELSE COALESCE(@hearing_at,hearing_at) END,
		limitation_date=CASE WHEN @clear_limitation_date THEN NULL ELSE COALESCE(@limitation_date,limitation_date) END,
		facts=COALESCE(@facts,facts), claims=COALESCE(@claims,claims), dispute_issues=COALESCE(@issues,dispute_issues),
		opposing_lawyer_name=COALESCE(@opposing_name,opposing_lawyer_name), opposing_law_firm=COALESCE(@opposing_firm,opposing_law_firm),
		opposing_lawyer_phone=COALESCE(@opposing_phone,opposing_lawyer_phone), version=version+1, updated_at=now()
		WHERE id=@case_id AND owner_id=@owner AND deleted_at IS NULL`, args)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if result.RowsAffected() == 0 {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "case not found")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeServerError(w, r, err)
		return
	}
	if input.NewClient != nil {
		a.audit(ctx, &user.ID, "create", "client", clientID, nil)
	}
	a.audit(r.Context(), &user.ID, "update", "case", &caseID, map[string]any{"owner": owner})
	a.getCase(w, r)
}

func (a *API) deleteCase(w http.ResponseWriter, r *http.Request) {
	caseID, err := parseUUIDParam(r, "caseID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid case id")
		return
	}
	user, _ := currentUser(r.Context())
	ctx := r.Context()
	tx, err := a.DB.Begin(ctx)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(ctx)
	var lockedID uuid.UUID
	err = tx.QueryRow(ctx, `SELECT id FROM cases c JOIN users u ON u.id=c.owner_id AND u.status='active'
		WHERE c.id=$1 AND c.owner_id=$2 AND c.deleted_at IS NULL FOR UPDATE OF c`, caseID, user.ID).Scan(&lockedID)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "case not found")
		return
	}
	rows, err := tx.Query(ctx, `SELECT id FROM ai_runs WHERE case_id=$1 AND status IN ('queued','running') FOR UPDATE`, caseID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	runIDs := make([]uuid.UUID, 0)
	for rows.Next() {
		var runID uuid.UUID
		if err := rows.Scan(&runID); err != nil {
			rows.Close()
			writeServerError(w, r, err)
			return
		}
		runIDs = append(runIDs, runID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		writeServerError(w, r, err)
		return
	}
	rows.Close()
	if _, err := tx.Exec(ctx, `UPDATE cases SET deleted_at=now(),version=version+1,updated_at=now() WHERE id=$1`, caseID); err != nil {
		writeServerError(w, r, err)
		return
	}
	if _, err := tx.Exec(ctx, `UPDATE ai_runs SET status='failed',completed_at=now(),error_code='CASE_DELETED',error_message='the case was deleted'
		WHERE case_id=$1 AND status IN ('queued','running')`, caseID); err != nil {
		writeServerError(w, r, err)
		return
	}
	if _, err := tx.Exec(ctx, `UPDATE transcriptions SET status='failed',error_message='the case was deleted',updated_at=now()
		WHERE case_id=$1 AND status IN ('queued','running')`, caseID); err != nil {
		writeServerError(w, r, err)
		return
	}
	if _, err := tx.Exec(ctx, `UPDATE document_ai_jobs j SET status='failed',error_message='the case was deleted',completed_at=now()
		FROM documents d WHERE d.id=j.document_id AND d.case_id=$1 AND j.status IN ('queued','running')`, caseID); err != nil {
		writeServerError(w, r, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeServerError(w, r, err)
		return
	}
	for _, runID := range runIDs {
		if cancel, ok := aiRunCancels.Load(runID.String()); ok {
			cancel.(context.CancelFunc)()
		}
	}
	a.audit(ctx, &user.ID, "delete", "case", &caseID, nil)
	w.WriteHeader(http.StatusNoContent)
}

func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func nullableTrimmed(value *string) any {
	if value == nil {
		return nil
	}
	return strings.TrimSpace(*value)
}

func validCaseBusinessType(value string) bool {
	return value == "litigation" || value == "consultation" || value == "preservation" || value == "filing" || value == "other"
}

func validCaseStage(value string) bool {
	return value == "intake" || value == "preparation" || value == "trial" || value == "execution" || value == "closed"
}

func (a *API) closeCase(w http.ResponseWriter, r *http.Request) {
	caseID, err := parseUUIDParam(r, "caseID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid case id")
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
	result, err := a.DB.Exec(r.Context(), `UPDATE cases SET status='closed', closed_at=now(), version=version+1, updated_at=now() WHERE id=$1 AND deleted_at IS NULL`, caseID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if result.RowsAffected() == 0 {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "case not found")
		return
	}
	a.audit(r.Context(), &user.ID, "close", "case", &caseID, nil)
	writeJSON(w, http.StatusOK, map[string]any{"id": caseID, "status": "closed"})
}

func (a *API) reopenCase(w http.ResponseWriter, r *http.Request) {
	caseID, err := parseUUIDParam(r, "caseID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid case id")
		return
	}
	user, _ := currentUser(r.Context())
	var stage string
	err = a.DB.QueryRow(r.Context(), `
		UPDATE cases SET status='active',closed_at=NULL,version=version+1,updated_at=now()
		WHERE id=$1 AND owner_id=$2 AND deleted_at IS NULL AND status='closed'
		  AND EXISTS(SELECT 1 FROM users WHERE id=$2 AND status='active')
		RETURNING stage`, caseID, user.ID).Scan(&stage)
	if err == pgx.ErrNoRows {
		owner, err := a.isCaseOwner(r.Context(), user.ID, caseID)
		switch {
		case err != nil:
			writeServerError(w, r, err)
		case !owner:
			writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "case not found")
		default:
			writeError(w, r, http.StatusConflict, "CASE_NOT_CLOSED", "only a closed case can be reopened")
		}
		return
	}
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "reopen", "case", &caseID, nil)
	writeJSON(w, http.StatusOK, map[string]any{"id": caseID, "status": "active", "stage": stage, "closedAt": nil})
}

func (a *API) listCollaborators(w http.ResponseWriter, r *http.Request) {
	caseID, err := parseUUIDParam(r, "caseID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid case id")
		return
	}
	if !a.caseAccessOrNotFound(w, r, caseID) {
		return
	}
	rows, err := a.DB.Query(r.Context(), `SELECT cc.user_id,u.email,u.display_name,cc.can_download_documents,cc.granted_at FROM case_collaborations cc JOIN users u ON u.id=cc.user_id WHERE cc.case_id=$1 AND cc.revoked_at IS NULL ORDER BY cc.granted_at`, caseID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var userID uuid.UUID
		var email *string
		var name string
		var canDownload bool
		var grantedAt time.Time
		if err := rows.Scan(&userID, &email, &name, &canDownload, &grantedAt); err != nil {
			writeServerError(w, r, err)
			return
		}
		items = append(items, map[string]any{"userId": userID, "email": email, "displayName": name, "canDownloadDocuments": canDownload, "grantedAt": grantedAt})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *API) addCollaborator(w http.ResponseWriter, r *http.Request) {
	caseID, err := parseUUIDParam(r, "caseID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid case id")
		return
	}
	ownerUser, _ := currentUser(r.Context())
	owner, err := a.isCaseOwner(r.Context(), ownerUser.ID, caseID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if !owner {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "case not found")
		return
	}
	var input struct {
		Identifier string `json:"identifier"`
		accountIdentifiers
		CanDownloadDocuments bool `json:"canDownloadDocuments"`
	}
	if err := decodeJSON(r, &input); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "invalid collaborator request")
		return
	}
	kind, value, ok := lookupIdentifier(input.Identifier, input.Email, input.Phone, input.Username)
	if !ok {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "provide one valid account identifier")
		return
	}
	var collaboratorID uuid.UUID
	err = a.DB.QueryRow(r.Context(), `SELECT u.id FROM users u WHERE `+kind.predicate()+` AND u.role='lawyer' AND u.status='active'`, value).Scan(&collaboratorID)
	if err == pgx.ErrNoRows {
		writeError(w, r, http.StatusNotFound, "USER_NOT_FOUND", "active lawyer not found")
		return
	}
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if collaboratorID == ownerUser.ID {
		writeError(w, r, http.StatusBadRequest, "INVALID_COLLABORATOR", "owner cannot be a collaborator")
		return
	}
	_, err = a.DB.Exec(r.Context(), `INSERT INTO case_collaborations(case_id,user_id,granted_by,can_download_documents,revoked_at) VALUES($1,$2,$3,$4,NULL) ON CONFLICT(case_id,user_id) DO UPDATE SET granted_by=EXCLUDED.granted_by,can_download_documents=EXCLUDED.can_download_documents,granted_at=now(),revoked_at=NULL`, caseID, collaboratorID, ownerUser.ID, input.CanDownloadDocuments)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &ownerUser.ID, "grant", "case_collaboration", &caseID, map[string]any{"user_id": collaboratorID, "can_download_documents": input.CanDownloadDocuments})
	writeJSON(w, http.StatusCreated, map[string]any{"caseId": caseID, "userId": collaboratorID, "canDownloadDocuments": input.CanDownloadDocuments})
}

func (a *API) removeCollaborator(w http.ResponseWriter, r *http.Request) {
	caseID, err := parseUUIDParam(r, "caseID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid case id")
		return
	}
	collaboratorID, err := uuid.Parse(chi.URLParam(r, "userID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid user id")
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
	_, err = a.DB.Exec(r.Context(), `UPDATE case_collaborations SET revoked_at=now() WHERE case_id=$1 AND user_id=$2 AND revoked_at IS NULL`, caseID, collaboratorID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "revoke", "case_collaboration", &caseID, map[string]any{"user_id": collaboratorID})
	_, _ = a.DB.Exec(r.Context(), `UPDATE transcriptions SET status='failed',error_message='case collaboration was revoked',updated_at=now() WHERE case_id=$1 AND owner_id=$2 AND status IN ('queued','running')`, caseID, collaboratorID)
	_, _ = a.DB.Exec(r.Context(), `UPDATE document_ai_jobs j SET status='failed',error_message='case collaboration was revoked',completed_at=now() FROM documents d WHERE d.id=j.document_id AND d.case_id=$1 AND j.owner_id=$2 AND j.status IN ('queued','running')`, caseID, collaboratorID)
	runningRows, queryErr := a.DB.Query(r.Context(), `SELECT id FROM ai_runs WHERE case_id=$1 AND user_id=$2 AND status IN ('queued','running')`, caseID, collaboratorID)
	if queryErr == nil {
		defer runningRows.Close()
		for runningRows.Next() {
			var runID uuid.UUID
			if runningRows.Scan(&runID) == nil {
				if cancelValue, ok := aiRunCancels.Load(runID.String()); ok {
					cancelValue.(context.CancelFunc)()
				}
				a.finishAIRun(r.Context(), runID, "CASE_ACCESS_REVOKED", "case collaboration was revoked")
			}
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

type partyInput struct {
	Name          string         `json:"name"`
	PartyRole     string         `json:"partyRole"`
	ClientID      *uuid.UUID     `json:"clientId"`
	NecessaryData map[string]any `json:"necessaryData"`
}

func (a *API) listParties(w http.ResponseWriter, r *http.Request) {
	caseID, err := parseUUIDParam(r, "caseID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid case id")
		return
	}
	if !a.caseAccessOrNotFound(w, r, caseID) {
		return
	}
	user, _ := currentUser(r.Context())
	rows, err := a.DB.Query(r.Context(), `SELECT p.id,p.name,p.party_role,c.id,p.necessary_fields,p.created_at,p.updated_at
		FROM case_parties p LEFT JOIN clients c ON c.id=p.client_id AND c.owner_id=$2 AND c.deleted_at IS NULL
		WHERE p.case_id=$1 ORDER BY p.created_at,p.id`, caseID, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id uuid.UUID
		var name, role string
		var clientID *uuid.UUID
		var fields []byte
		var createdAt, updatedAt time.Time
		if err := rows.Scan(&id, &name, &role, &clientID, &fields, &createdAt, &updatedAt); err != nil {
			writeServerError(w, r, err)
			return
		}
		items = append(items, map[string]any{"id": id, "name": name, "partyRole": role, "clientId": clientID, "necessaryData": rawJSON(fields), "createdAt": createdAt, "updatedAt": updatedAt})
	}
	if err := rows.Err(); err != nil {
		writeServerError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *API) createParty(w http.ResponseWriter, r *http.Request) {
	caseID, err := parseUUIDParam(r, "caseID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid case id")
		return
	}
	if !a.caseAccessOrNotFound(w, r, caseID) {
		return
	}
	var input partyInput
	if err := decodeJSON(r, &input); err != nil || strings.TrimSpace(input.Name) == "" || strings.TrimSpace(input.PartyRole) == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "name and partyRole are required")
		return
	}
	user, _ := currentUser(r.Context())
	owner, err := a.isCaseOwner(r.Context(), user.ID, caseID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if !owner {
		writeError(w, r, http.StatusForbidden, "ACTION_FORBIDDEN", "only the case owner can update parties")
		return
	}
	if input.ClientID != nil && !a.clientOwnedBy(r, user.ID, *input.ClientID) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "client not found")
		return
	}
	id, err := insertCaseParty(r.Context(), a.DB, caseID, input)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "create", "case_party", &id, map[string]any{"case_id": caseID})
	writeJSON(w, http.StatusCreated, map[string]any{"id": id})
}

func insertCaseParty(ctx context.Context, q rowQuerier, caseID uuid.UUID, input partyInput) (uuid.UUID, error) {
	var id uuid.UUID
	err := q.QueryRow(ctx, `INSERT INTO case_parties(case_id,client_id,name,party_role,necessary_fields) VALUES($1,$2,$3,$4,$5) RETURNING id`, caseID, input.ClientID, strings.TrimSpace(input.Name), strings.TrimSpace(input.PartyRole), mustJSON(input.NecessaryData)).Scan(&id)
	return id, err
}

func (a *API) updateParty(w http.ResponseWriter, r *http.Request) {
	caseID, err := parseUUIDParam(r, "caseID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid case id")
		return
	}
	if !a.caseAccessOrNotFound(w, r, caseID) {
		return
	}
	partyID, err := uuid.Parse(chi.URLParam(r, "partyID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid party id")
		return
	}
	var input partyInput
	if err := decodeJSON(r, &input); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "invalid party body")
		return
	}
	user, _ := currentUser(r.Context())
	owner, err := a.isCaseOwner(r.Context(), user.ID, caseID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if !owner {
		writeError(w, r, http.StatusForbidden, "ACTION_FORBIDDEN", "only the case owner can update parties")
		return
	}
	if input.ClientID != nil && !a.clientOwnedBy(r, user.ID, *input.ClientID) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "client not found")
		return
	}
	result, err := a.DB.Exec(r.Context(), `UPDATE case_parties SET name=COALESCE(NULLIF($1,''),name),party_role=COALESCE(NULLIF($2,''),party_role),client_id=COALESCE($3,client_id),necessary_fields=CASE WHEN $4::jsonb IS NULL THEN necessary_fields ELSE $4 END,updated_at=now() WHERE id=$5 AND case_id=$6`, input.Name, input.PartyRole, input.ClientID, nullableJSON(input.NecessaryData), partyID, caseID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if result.RowsAffected() == 0 {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "party not found")
		return
	}
	a.audit(r.Context(), &user.ID, "update", "case_party", &partyID, map[string]any{"case_id": caseID})
	writeJSON(w, http.StatusOK, map[string]any{"id": partyID})
}

func (a *API) deleteParty(w http.ResponseWriter, r *http.Request) {
	caseID, err := parseUUIDParam(r, "caseID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid case id")
		return
	}
	partyID, err := uuid.Parse(chi.URLParam(r, "partyID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid party id")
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
	result, err := a.DB.Exec(r.Context(), `DELETE FROM case_parties p USING cases c JOIN users u ON u.id=c.owner_id
		WHERE p.id=$1 AND p.case_id=$2 AND c.id=p.case_id AND c.owner_id=$3 AND c.deleted_at IS NULL AND u.status='active'`, partyID, caseID, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if result.RowsAffected() == 0 {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "party not found")
		return
	}
	a.audit(r.Context(), &user.ID, "delete", "case_party", &partyID, map[string]any{"case_id": caseID})
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) clientOwnedBy(r *http.Request, userID, clientID uuid.UUID) bool {
	var exists bool
	err := a.DB.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM clients WHERE id=$1 AND owner_id=$2 AND deleted_at IS NULL)`, clientID, userID).Scan(&exists)
	return err == nil && exists
}

func nullableJSON(value map[string]any) any {
	if value == nil {
		return nil
	}
	return mustJSON(value)
}

func rawJSON(value []byte) any {
	if len(value) == 0 {
		return map[string]any{}
	}
	return json.RawMessage(value)
}

func mustJSON(value any) []byte {
	if value == nil {
		return []byte(`{}`)
	}
	data, _ := json.Marshal(value)
	return data
}
