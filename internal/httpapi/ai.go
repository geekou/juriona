package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type aiSessionInput struct {
	CaseID *uuid.UUID `json:"caseId"`
	Title  string     `json:"title"`
}

type aiRunInput struct {
	Message               string   `json:"message"`
	Thinking              string   `json:"thinking"`
	AgentMode             string   `json:"agentMode"`
	ExternalScope         string   `json:"externalScope"`
	PublicSearchConfirmed bool     `json:"publicSearchConfirmed"`
	DocumentIDs           []string `json:"documentIds"`
	DocumentsConfirmed    bool     `json:"documentsConfirmed"`
}

type aiProfileInput struct {
	Model       string `json:"model"`
	BaseURL     string `json:"baseUrl"`
	APIKey      string `json:"apiKey"`
	ClearAPIKey bool   `json:"clearApiKey"`
	Thinking    string `json:"thinkingDefault"`
	Enabled     *bool  `json:"enabled"`
}

var aiRunCancels sync.Map

func (a *API) createAISession(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	var input aiSessionInput
	if err := decodeJSON(r, &input); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "invalid AI session body")
		return
	}
	if input.CaseID != nil && !a.caseAccessForOwnerOrCollaborator(r, user.ID, *input.CaseID) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "case not found")
		return
	}
	var id uuid.UUID
	err := a.DB.QueryRow(r.Context(), `INSERT INTO ai_sessions(user_id,case_id,title) VALUES($1,$2,$3) RETURNING id`, user.ID, input.CaseID, nullableString(input.Title)).Scan(&id)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "create", "ai_session", &id, map[string]any{"case_id": input.CaseID})
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "caseId": input.CaseID, "title": input.Title})
}

func (a *API) getAIProfile(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	var model, baseURL, thinking string
	var enabled bool
	var ciphertext []byte
	err := a.DB.QueryRow(r.Context(), `SELECT model,base_url,thinking_default,enabled,api_key_ciphertext FROM ai_profiles WHERE user_id=$1 AND provider='deepseek'`, user.ID).Scan(&model, &baseURL, &thinking, &enabled, &ciphertext)
	if err == pgx.ErrNoRows {
		writeJSON(w, http.StatusOK, map[string]any{"provider": "deepseek", "model": a.Config.DeepSeekModel, "baseUrl": a.Config.DeepSeekBaseURL, "thinkingDefault": "high", "enabled": false, "apiKeyConfigured": false})
		return
	}
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"provider": "deepseek", "model": model, "baseUrl": baseURL, "thinkingDefault": thinking, "enabled": enabled, "apiKeyConfigured": len(ciphertext) > 0})
}

func (a *API) updateAIProfile(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	var input aiProfileInput
	if err := decodeJSON(r, &input); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "invalid AI profile body")
		return
	}
	if input.Model == "" {
		input.Model = a.Config.DeepSeekModel
	}
	if input.BaseURL == "" {
		input.BaseURL = a.Config.DeepSeekBaseURL
	}
	if err := validateAIBaseURL(input.BaseURL, a.Config.Environment); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_BASE_URL", err.Error())
		return
	}
	if input.Thinking == "" {
		input.Thinking = "high"
	}
	if input.Thinking != "none" && input.Thinking != "low" && input.Thinking != "high" && input.Thinking != "max" {
		writeError(w, r, http.StatusBadRequest, "INVALID_THINKING", "thinkingDefault is invalid")
		return
	}
	if input.APIKey != "" && input.ClearAPIKey {
		writeError(w, r, http.StatusBadRequest, "INVALID_CREDENTIAL_UPDATE", "apiKey and clearApiKey cannot both be used")
		return
	}
	enabled := true
	if input.Enabled != nil {
		enabled = *input.Enabled
	}
	var ciphertext []byte
	keyVersion := ""
	var err error
	if input.APIKey != "" {
		ciphertext, keyVersion, err = a.sealSecret(r.Context(), input.APIKey)
		if err != nil {
			writeError(w, r, http.StatusServiceUnavailable, "ENCRYPTION_UNAVAILABLE", "credential encryption is not configured")
			return
		}
	} else if !input.ClearAPIKey {
		_ = a.DB.QueryRow(r.Context(), `SELECT api_key_ciphertext,coalesce(api_key_key_version,'') FROM ai_profiles WHERE user_id=$1 AND provider='deepseek'`, user.ID).Scan(&ciphertext, &keyVersion)
	}
	_, err = a.DB.Exec(r.Context(), `INSERT INTO ai_profiles(user_id,provider,model,base_url,api_key_ciphertext,api_key_key_version,thinking_default,enabled) VALUES($1,'deepseek',$2,$3,$4,$5,$6,$7) ON CONFLICT(user_id,provider) DO UPDATE SET model=EXCLUDED.model,base_url=EXCLUDED.base_url,api_key_ciphertext=CASE WHEN $8 THEN NULL WHEN EXCLUDED.api_key_ciphertext IS NOT NULL THEN EXCLUDED.api_key_ciphertext ELSE ai_profiles.api_key_ciphertext END,api_key_key_version=CASE WHEN $8 THEN NULL WHEN EXCLUDED.api_key_ciphertext IS NOT NULL THEN EXCLUDED.api_key_key_version ELSE ai_profiles.api_key_key_version END,thinking_default=EXCLUDED.thinking_default,enabled=EXCLUDED.enabled,updated_at=now()`, user.ID, input.Model, input.BaseURL, nullableBytes(ciphertext), keyVersion, input.Thinking, enabled, input.ClearAPIKey)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "update", "ai_profile", &user.ID, map[string]any{"provider": "deepseek", "model": input.Model, "api_key_changed": input.APIKey != "" || input.ClearAPIKey, "api_key_cleared": input.ClearAPIKey})
	if a.runtime != nil {
		a.runtime.invalidate(user.ID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"provider": "deepseek", "model": input.Model, "baseUrl": input.BaseURL, "thinkingDefault": input.Thinking, "enabled": enabled, "apiKeyConfigured": len(ciphertext) > 0 && !input.ClearAPIKey})
}

func nullableBytes(value []byte) any {
	if len(value) == 0 {
		return nil
	}
	return value
}

func (a *API) listAISessions(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	rows, err := a.DB.Query(r.Context(), `SELECT id,case_id,coalesce(title,''),created_at,updated_at FROM ai_sessions WHERE user_id=$1 ORDER BY updated_at DESC LIMIT 100`, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id uuid.UUID
		var caseID *uuid.UUID
		var title string
		var createdAt, updatedAt time.Time
		if err := rows.Scan(&id, &caseID, &title, &createdAt, &updatedAt); err != nil {
			writeServerError(w, r, err)
			return
		}
		if caseID != nil && !a.caseAccessForOwnerOrCollaborator(r, user.ID, *caseID) {
			continue
		}
		items = append(items, map[string]any{"id": id, "caseId": caseID, "title": title, "createdAt": createdAt, "updatedAt": updatedAt})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *API) createAIRun(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	sessionID, err := uuid.Parse(chi.URLParam(r, "sessionID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid session id")
		return
	}
	var input aiRunInput
	if err := decodeJSON(r, &input); err != nil || strings.TrimSpace(input.Message) == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "message is required")
		return
	}
	if input.AgentMode == "" {
		input.AgentMode = string(agentModeCoordinator)
	}
	if !validAgentMode(input.AgentMode) {
		writeError(w, r, http.StatusBadRequest, "INVALID_AGENT_MODE", "agentMode must be coordinator, chain, parallel, cycle, team, swarm, graph, a2a or workflow")
		return
	}
	var caseID *uuid.UUID
	err = a.DB.QueryRow(r.Context(), `SELECT case_id FROM ai_sessions WHERE id=$1 AND user_id=$2`, sessionID, user.ID).Scan(&caseID)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "AI session not found")
		return
	}
	if caseID != nil && !a.caseAccessForOwnerOrCollaborator(r, user.ID, *caseID) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "AI session not found")
		return
	}
	if input.ExternalScope == "" {
		input.ExternalScope = "none"
	}
	if input.ExternalScope != "none" && input.ExternalScope != "public_search" && input.ExternalScope != "approved_documents" {
		writeError(w, r, http.StatusBadRequest, "INVALID_EXTERNAL_SCOPE", "externalScope is invalid")
		return
	}
	if input.ExternalScope == "public_search" && !input.PublicSearchConfirmed {
		writeError(w, r, http.StatusBadRequest, "PUBLIC_SEARCH_CONFIRMATION_REQUIRED", "confirm that the current prompt may be sent to DeepSeek web tools")
		return
	}
	if input.ExternalScope == "none" && len(input.DocumentIDs) > 0 {
		writeError(w, r, http.StatusBadRequest, "INVALID_DOCUMENT_SCOPE", "documentIds require externalScope=approved_documents")
		return
	}
	documentFiles, snapshot, err := a.resolveApprovedDocuments(r.Context(), user.ID, caseID, input)
	if err != nil {
		writeError(w, r, http.StatusUnprocessableEntity, "AI_DOCUMENT_SCOPE_INVALID", err.Error())
		return
	}
	var runID uuid.UUID
	tx, err := a.DB.Begin(r.Context())
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	err = tx.QueryRow(r.Context(), `INSERT INTO ai_runs(session_id,user_id,case_id,status,provider,model,access_snapshot,external_scope,agent_mode) VALUES($1,$2,$3,'queued','deepseek',$4,$5,$6,$7) RETURNING id`, sessionID, user.ID, caseID, a.Config.DeepSeekModel, mustJSON(map[string]any{"caseId": caseID, "userId": user.ID, "documents": snapshot, "agentMode": input.AgentMode}), input.ExternalScope, input.AgentMode).Scan(&runID)
	if err == nil {
		_, err = tx.Exec(r.Context(), `INSERT INTO ai_messages(run_id,session_id,role,content) VALUES($1,$2,'user',$3)`, runID, sessionID, input.Message)
	}
	if err == nil {
		_, err = tx.Exec(r.Context(), `INSERT INTO ai_run_events(run_id,sequence,event_type,data) VALUES($1,1,'run.started',$2)`, runID, mustJSON(map[string]any{"runId": runID}))
	}
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "create", "ai_run", &runID, map[string]any{"session_id": sessionID, "external_scope": input.ExternalScope})
	go a.runAgentRuntime(context.Background(), runID, sessionID, user, caseID, input, documentFiles)
	writeJSON(w, http.StatusAccepted, map[string]any{"runId": runID, "status": "queued", "agentMode": input.AgentMode, "eventsUrl": "/api/v1/ai/runs/" + runID.String() + "/events"})
}

func (a *API) getAIRun(w http.ResponseWriter, r *http.Request) {
	runID, err := uuid.Parse(chi.URLParam(r, "runID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid run id")
		return
	}
	user, _ := currentUser(r.Context())
	var status, provider, model, agentMode string
	var caseID *uuid.UUID
	var createdAt, startedAt, completedAt *time.Time
	var errorCode, errorMessage *string
	err = a.DB.QueryRow(r.Context(), `SELECT status,provider,model,agent_mode,case_id,created_at,started_at,completed_at,error_code,error_message FROM ai_runs WHERE id=$1 AND user_id=$2`, runID, user.ID).Scan(&status, &provider, &model, &agentMode, &caseID, &createdAt, &startedAt, &completedAt, &errorCode, &errorMessage)
	if err != nil || (caseID != nil && !a.caseAccessForOwnerOrCollaborator(r, user.ID, *caseID)) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "AI run not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": runID, "status": status, "provider": provider, "model": model, "agentMode": agentMode, "caseId": caseID, "createdAt": createdAt, "startedAt": startedAt, "completedAt": completedAt, "errorCode": errorCode, "errorMessage": errorMessage})
}

func (a *API) cancelAIRun(w http.ResponseWriter, r *http.Request) {
	runID, err := uuid.Parse(chi.URLParam(r, "runID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid run id")
		return
	}
	user, _ := currentUser(r.Context())
	var caseID *uuid.UUID
	var status string
	if err := a.DB.QueryRow(r.Context(), `SELECT status,case_id FROM ai_runs WHERE id=$1 AND user_id=$2`, runID, user.ID).Scan(&status, &caseID); err != nil || (caseID != nil && !a.caseAccessForOwnerOrCollaborator(r, user.ID, *caseID)) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "AI run not found")
		return
	}
	if cancelValue, ok := aiRunCancels.Load(runID.String()); ok {
		cancelValue.(context.CancelFunc)()
	}
	_ = a.agentRuntime().cancel(user.ID, runID)
	if status == "queued" || status == "running" {
		a.finishAIRun(r.Context(), runID, "AI_CANCELLED", "AI run cancelled by user")
	}
	_ = a.DB.QueryRow(r.Context(), `SELECT status FROM ai_runs WHERE id=$1 AND user_id=$2`, runID, user.ID).Scan(&status)
	a.audit(r.Context(), &user.ID, "cancel", "ai_run", &runID, nil)
	response := map[string]any{"id": runID, "status": status}
	if status == "failed" {
		response["errorCode"] = "AI_CANCELLED"
	}
	writeJSON(w, http.StatusOK, response)
}

func (a *API) streamAIRun(w http.ResponseWriter, r *http.Request) {
	runID, err := uuid.Parse(chi.URLParam(r, "runID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid run id")
		return
	}
	user, _ := currentUser(r.Context())
	var caseID *uuid.UUID
	var status string
	err = a.DB.QueryRow(r.Context(), `SELECT status,case_id FROM ai_runs WHERE id=$1 AND user_id=$2`, runID, user.ID).Scan(&status, &caseID)
	if err != nil || (caseID != nil && !a.caseAccessForOwnerOrCollaborator(r, user.ID, *caseID)) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "AI run not found")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, r, http.StatusInternalServerError, "STREAM_UNSUPPORTED", "streaming is unavailable")
		return
	}
	lastID := 0
	if value := r.Header.Get("Last-Event-ID"); value != "" {
		fmt.Sscanf(value, "%d", &lastID)
	}
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	for {
		if caseID != nil && !a.caseAccessForOwnerOrCollaborator(r, user.ID, *caseID) {
			return
		}
		rows, err := a.DB.Query(r.Context(), `SELECT sequence,event_type,data FROM ai_run_events WHERE run_id=$1 AND sequence>$2 ORDER BY sequence`, runID, lastID)
		if err != nil {
			writeServerError(w, r, err)
			return
		}
		emitted := false
		for rows.Next() {
			var sequence int
			var eventType string
			var data []byte
			if err := rows.Scan(&sequence, &eventType, &data); err != nil {
				rows.Close()
				writeServerError(w, r, err)
				return
			}
			fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", sequence, eventType, data)
			flusher.Flush()
			lastID = sequence
			emitted = true
		}
		rows.Close()
		if emitted && (status == "completed" || status == "failed") {
			return
		}
		if status == "completed" || status == "failed" {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-deadline.C:
			return
		case <-time.After(300 * time.Millisecond):
		}
		_ = a.DB.QueryRow(r.Context(), `SELECT status FROM ai_runs WHERE id=$1`, runID).Scan(&status)
	}
}

type approvedDocument struct {
	DocumentID     uuid.UUID `json:"documentId"`
	VersionID      uuid.UUID `json:"versionId"`
	ProviderFileID string    `json:"providerFileId"`
	Filename       string    `json:"filename"`
}

func (a *API) resolveApprovedDocuments(ctx context.Context, userID uuid.UUID, caseID *uuid.UUID, input aiRunInput) ([]runtimeFile, []approvedDocument, error) {
	if input.ExternalScope != "approved_documents" {
		if len(input.DocumentIDs) > 0 {
			return nil, nil, fmt.Errorf("documentIds require externalScope=approved_documents")
		}
		return nil, []approvedDocument{}, nil
	}
	if !input.DocumentsConfirmed {
		return nil, nil, fmt.Errorf("documentsConfirmed=true is required before external document processing")
	}
	if caseID == nil {
		return nil, nil, fmt.Errorf("approved documents require a case-bound AI session")
	}
	if len(input.DocumentIDs) == 0 || len(input.DocumentIDs) > 20 {
		return nil, nil, fmt.Errorf("between 1 and 20 documentIds are required")
	}
	files := make([]runtimeFile, 0, len(input.DocumentIDs))
	snapshot := make([]approvedDocument, 0, len(input.DocumentIDs))
	seen := make(map[uuid.UUID]struct{}, len(input.DocumentIDs))
	for _, value := range input.DocumentIDs {
		documentID, err := uuid.Parse(value)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid documentId")
		}
		if _, ok := seen[documentID]; ok {
			continue
		}
		seen[documentID] = struct{}{}
		if !a.caseAccessForOwnerOrCollaboratorRequest(ctx, userID, *caseID) {
			return nil, nil, fmt.Errorf("case access is no longer available")
		}
		var versionID uuid.UUID
		var providerFileID, filename string
		var ownerID, documentCaseID uuid.UUID
		var scanStatus string
		err = a.DB.QueryRow(ctx, `SELECT d.owner_id,d.case_id,v.id,v.original_filename,v.scan_status,f.provider_file_id FROM documents d JOIN LATERAL(SELECT id,original_filename,scan_status FROM document_versions WHERE document_id=d.id ORDER BY version_number DESC LIMIT 1)v ON true JOIN ai_external_files f ON f.document_version_id=v.id AND f.user_id=$2 AND f.provider='deepseek' AND f.deleted_at IS NULL AND (f.expires_at IS NULL OR f.expires_at>now()) WHERE d.id=$1 AND d.deleted_at IS NULL`, documentID, userID).Scan(&ownerID, &documentCaseID, &versionID, &filename, &scanStatus, &providerFileID)
		if err != nil || documentCaseID != *caseID || (ownerID != userID && !a.caseAccessForOwnerOrCollaboratorRequest(ctx, userID, documentCaseID)) {
			return nil, nil, fmt.Errorf("document is not available for this case or has not been externally uploaded")
		}
		if scanStatus != "passed" {
			return nil, nil, fmt.Errorf("document scan has not passed")
		}
		files = append(files, runtimeFile{ProviderID: providerFileID, Filename: filename})
		snapshot = append(snapshot, approvedDocument{DocumentID: documentID, VersionID: versionID, ProviderFileID: providerFileID, Filename: filename})
	}
	return files, snapshot, nil
}

func (a *API) caseAccessForOwnerOrCollaboratorRequest(ctx context.Context, userID, caseID uuid.UUID) bool {
	allowed, err := a.canAccessCase(ctx, userID, caseID)
	return err == nil && allowed
}

func (a *API) runAgentRuntime(ctx context.Context, runID, sessionID uuid.UUID, user User, caseID *uuid.UUID, input aiRunInput, files []runtimeFile) {
	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	if caseID != nil {
		allowed, err := a.canAccessCase(ctx, user.ID, *caseID)
		if err != nil || !allowed {
			a.finishAIRun(ctx, runID, "CASE_ACCESS_REVOKED", "case access was revoked before the AI run started")
			return
		}
	}
	stream, err := a.agentRuntime().run(ctx, user.ID, sessionID.String(), runID.String(), input.Message, input.Thinking, input.ExternalScope, input.AgentMode, files)
	if err != nil {
		a.finishAIRun(ctx, runID, "AI_RUNTIME_ERROR", err.Error())
		return
	}
	_, _ = a.DB.Exec(ctx, `UPDATE ai_runs SET status='running',started_at=now() WHERE id=$1`, runID)
	sequence := 1
	var content, reasoning strings.Builder
	runFailed := false
	sawPartialContent := false
	sawCompletionEvent := false
	for evt := range stream {
		if caseID != nil {
			allowed, accessErr := a.canAccessCase(ctx, user.ID, *caseID)
			if accessErr != nil || !allowed {
				a.finishAIRun(ctx, runID, "CASE_ACCESS_REVOKED", "case access was revoked during the AI run")
				return
			}
		}
		persistRuntimeEvent(ctx, a.DB, runID, &sequence, evt)
		if evt != nil && evt.IsRunnerCompletion() {
			sawCompletionEvent = true
		}
		if evt != nil && evt.IsError() && evt.Response != nil && evt.Response.Error != nil {
			runFailed = true
			a.finishAIRun(ctx, runID, "AI_RUNTIME_ERROR", evt.Response.Error.Message)
			break
		}
		if evt == nil || evt.Response == nil || len(evt.Response.Choices) == 0 {
			continue
		}
		choice := evt.Response.Choices[0]
		contentDelta := choice.Delta.Content
		if contentDelta != "" {
			sawPartialContent = true
		}
		if contentDelta == "" && !sawPartialContent && !evt.Response.IsPartial {
			contentDelta = choice.Message.Content
		}
		if contentDelta != "" {
			content.WriteString(contentDelta)
		}
		reasoningDelta := choice.Delta.ReasoningContent
		if reasoningDelta == "" && !evt.Response.IsPartial {
			reasoningDelta = choice.Message.ReasoningContent
		}
		if reasoningDelta != "" {
			reasoning.WriteString(reasoningDelta)
		}
	}
	if ctx.Err() != nil {
		a.finishAIRun(context.Background(), runID, "AI_TIMEOUT", "AI run exceeded the execution time limit")
		return
	}
	tx, txErr := a.DB.Begin(ctx)
	if txErr != nil {
		a.finishAIRun(context.Background(), runID, "AI_PERSISTENCE_ERROR", "failed to finalize AI run")
		return
	}
	defer tx.Rollback(ctx)
	if _, txErr = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, runID.String()); txErr != nil {
		_ = tx.Rollback(ctx)
		a.finishAIRun(context.Background(), runID, "AI_PERSISTENCE_ERROR", "failed to finalize AI run")
		return
	}
	var currentStatus string
	if txErr = tx.QueryRow(ctx, `SELECT status FROM ai_runs WHERE id=$1 FOR UPDATE`, runID).Scan(&currentStatus); txErr != nil {
		return
	}
	if content.Len() > 0 || reasoning.Len() > 0 {
		_, txErr = tx.Exec(ctx, `INSERT INTO ai_messages(run_id,session_id,role,content,reasoning_content) VALUES($1,$2,'assistant',$3,$4)`, runID, sessionID, content.String(), reasoning.String())
	}
	if txErr == nil && currentStatus != "failed" && !runFailed {
		if !sawCompletionEvent {
			var sequence int
			txErr = tx.QueryRow(ctx, `SELECT coalesce(max(sequence), 0)+1 FROM ai_run_events WHERE run_id=$1`, runID).Scan(&sequence)
			if txErr == nil {
				_, txErr = tx.Exec(ctx, `INSERT INTO ai_run_events(run_id,sequence,event_type,data) VALUES($1,$2,'run.completed',$3)`, runID, sequence, mustJSON(map[string]any{"content": content.String()}))
			}
		}
		if txErr == nil {
			_, txErr = tx.Exec(ctx, `UPDATE ai_runs SET status='completed',completed_at=now() WHERE id=$1 AND status NOT IN ('failed','completed')`, runID)
		}
	}
	if txErr != nil {
		_ = tx.Rollback(ctx)
		a.finishAIRun(context.Background(), runID, "AI_PERSISTENCE_ERROR", "failed to finalize AI run")
		return
	}
	_ = tx.Commit(ctx)
}

func (a *API) addAIEvent(ctx context.Context, runID uuid.UUID, sequence int, eventType string, data any) {
	tx, err := a.DB.Begin(ctx)
	if err != nil {
		return
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, runID.String()); err != nil {
		return
	}
	var nextSequence int
	if err := tx.QueryRow(ctx, `SELECT coalesce(max(sequence), 0)+1 FROM ai_run_events WHERE run_id=$1`, runID).Scan(&nextSequence); err != nil {
		return
	}
	if _, err := tx.Exec(ctx, `INSERT INTO ai_run_events(run_id,sequence,event_type,data) VALUES($1,$2,$3,$4)`, runID, nextSequence, eventType, mustJSON(data)); err != nil {
		return
	}
	_ = tx.Commit(ctx)
}
func (a *API) finishAIRun(ctx context.Context, runID uuid.UUID, code, message string) {
	if ctx.Err() != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
	}
	tx, err := a.DB.Begin(ctx)
	if err != nil {
		return
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, runID.String()); err != nil {
		return
	}
	var status string
	if err := tx.QueryRow(ctx, `SELECT status FROM ai_runs WHERE id=$1 FOR UPDATE`, runID).Scan(&status); err != nil {
		return
	}
	if status == "completed" || status == "failed" {
		return
	}
	var sequence int
	if err := tx.QueryRow(ctx, `SELECT coalesce(max(sequence), 0)+1 FROM ai_run_events WHERE run_id=$1`, runID).Scan(&sequence); err != nil {
		return
	}
	if _, err := tx.Exec(ctx, `INSERT INTO ai_run_events(run_id,sequence,event_type,data) VALUES($1,$2,'run.failed',$3)`, runID, sequence, mustJSON(map[string]any{"code": code, "message": message})); err != nil {
		return
	}
	if _, err := tx.Exec(ctx, `UPDATE ai_runs SET status='failed',completed_at=now(),error_code=$1,error_message=$2 WHERE id=$3`, code, message, runID); err != nil {
		return
	}
	_ = tx.Commit(ctx)
}
