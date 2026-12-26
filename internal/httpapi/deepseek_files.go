package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type deepSeekFileResponse struct {
	ID       string `json:"id"`
	Purpose  string `json:"purpose"`
	Filename string `json:"filename"`
}

type deepSeekASRResponse struct {
	RequestID  string `json:"request_id"`
	Text       string `json:"text"`
	DurationMS int64  `json:"duration_ms"`
}

func (a *API) deepSeekCredential(ctx context.Context, userID uuid.UUID) (baseURL, apiKey string, err error) {
	baseURL = a.Config.DeepSeekBaseURL
	var encrypted []byte
	var keyVersion string
	if err = a.DB.QueryRow(ctx, `SELECT base_url,api_key_ciphertext,coalesce(api_key_key_version,'') FROM ai_profiles WHERE user_id=$1 AND provider='deepseek' AND enabled=true`, userID).Scan(&baseURL, &encrypted, &keyVersion); err != nil {
		return "", "", err
	}
	apiKey, err = a.openSecret(ctx, encrypted, keyVersion)
	return strings.TrimRight(baseURL, "/"), apiKey, err
}

func (a *API) uploadDeepSeekFile(w http.ResponseWriter, r *http.Request) {
	documentID, err := uuid.Parse(chi.URLParam(r, "documentID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid document id")
		return
	}
	user, _ := currentUser(r.Context())
	var input struct {
		Purpose   string `json:"purpose"`
		Confirmed bool   `json:"confirmed"`
	}
	if err := decodeJSON(r, &input); err != nil || !input.Confirmed {
		writeError(w, r, http.StatusBadRequest, "EXTERNAL_CONFIRMATION_REQUIRED", "explicit confirmation is required before sending a document externally")
		return
	}
	if input.Purpose == "" {
		input.Purpose = "text_recognition"
	}
	if input.Purpose != "text_recognition" && input.Purpose != "rich_layout_recognition" && input.Purpose != "user_data" {
		writeError(w, r, http.StatusBadRequest, "INVALID_PURPOSE", "unsupported DeepSeek file purpose")
		return
	}
	var caseID, versionID uuid.UUID
	var ownerID uuid.UUID
	var storageKey, filename, scanStatus string
	err = a.DB.QueryRow(r.Context(), `SELECT d.case_id,d.owner_id,v.id,v.storage_key,v.original_filename,v.scan_status FROM documents d JOIN LATERAL(SELECT * FROM document_versions WHERE document_id=d.id ORDER BY version_number DESC LIMIT 1)v ON true WHERE d.id=$1 AND d.deleted_at IS NULL`, documentID).Scan(&caseID, &ownerID, &versionID, &storageKey, &filename, &scanStatus)
	if err != nil || ownerID != user.ID {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "document not found")
		return
	}
	active, activeErr := a.isUserActive(r.Context(), user.ID)
	if activeErr != nil {
		writeServerError(w, r, activeErr)
		return
	}
	if !active {
		writeError(w, r, http.StatusUnauthorized, "UNAUTHENTICATED", "account is disabled")
		return
	}
	if ok, e := a.isCaseOwner(r.Context(), user.ID, caseID); e != nil {
		writeServerError(w, r, e)
		return
	} else if !ok {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "document not found")
		return
	}
	if scanStatus != "passed" {
		writeError(w, r, http.StatusConflict, "DOCUMENT_SCAN_REQUIRED", "document scan has not passed")
		return
	}
	baseURL, key, err := a.deepSeekCredential(r.Context(), user.ID)
	if err != nil || key == "" {
		writeError(w, r, http.StatusServiceUnavailable, "AI_NOT_CONFIGURED", "DeepSeek credential is not configured")
		return
	}
	path, err := safeExistingStoragePath(a.Config.FileStorageDir, storageKey)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "FILE_NOT_FOUND", "document content is not available")
		return
	}
	file, err := os.Open(path)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "FILE_NOT_FOUND", "document content is not available")
		return
	}
	defer file.Close()
	providerID, err := uploadDeepSeekMultipart(r.Context(), baseURL+"/files", key, input.Purpose, filename, file)
	if err != nil {
		writeError(w, r, http.StatusBadGateway, "DEEPSEEK_FILES_FAILED", err.Error())
		return
	}
	var id uuid.UUID
	err = a.DB.QueryRow(r.Context(), `INSERT INTO ai_external_files(user_id,document_version_id,provider,provider_file_id,purpose,expires_at) VALUES($1,$2,'deepseek',$3,$4,now()+interval '30 days') ON CONFLICT(user_id,document_version_id,provider,purpose) DO UPDATE SET provider_file_id=EXCLUDED.provider_file_id,expires_at=EXCLUDED.expires_at,deleted_at=NULL RETURNING id`, user.ID, versionID, providerID, input.Purpose).Scan(&id)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "external_upload", "ai_external_file", &id, map[string]any{"document_id": documentID, "purpose": input.Purpose})
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "documentId": documentID, "versionId": versionID, "provider": "deepseek", "providerFileId": providerID, "purpose": input.Purpose})
}

func uploadDeepSeekMultipart(ctx context.Context, endpoint, key, purpose, filename string, reader io.Reader) (string, error) {
	return uploadDeepSeekFileWithTTL(ctx, externalHTTPClient(2*time.Minute), endpoint, key, purpose, filename, reader, 2592000)
}

func uploadDeepSeekFileWithTTL(ctx context.Context, client *http.Client, endpoint, key, purpose, filename string, reader io.Reader, seconds int) (string, error) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("purpose", purpose); err != nil {
		return "", err
	}
	if err := writer.WriteField("expires_after[anchor]", "created_at"); err != nil {
		return "", err
	}
	if err := writer.WriteField("expires_after[seconds]", strconv.Itoa(seconds)); err != nil {
		return "", err
	}
	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(part, reader); err != nil {
		return "", err
	}
	if err := writer.Close(); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("DeepSeek files HTTP %d: %s", resp.StatusCode, string(data))
	}
	var result deepSeekFileResponse
	if err := json.Unmarshal(data, &result); err != nil {
		return "", err
	}
	if result.ID == "" {
		return "", fmt.Errorf("DeepSeek returned no file id")
	}
	return result.ID, nil
}

func (a *API) listExternalFiles(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	rows, err := a.DB.Query(r.Context(), `SELECT f.id,f.document_version_id,f.provider,f.provider_file_id,f.purpose,f.expires_at,f.created_at,v.document_id,d.case_id FROM ai_external_files f JOIN document_versions v ON v.id=f.document_version_id JOIN documents d ON d.id=v.document_id WHERE f.user_id=$1 AND f.deleted_at IS NULL ORDER BY f.created_at DESC`, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id, versionID, documentID, caseID uuid.UUID
		var provider, providerID, purpose string
		var expires, created *time.Time
		if err := rows.Scan(&id, &versionID, &provider, &providerID, &purpose, &expires, &created, &documentID, &caseID); err != nil {
			writeServerError(w, r, err)
			return
		}
		if !a.caseAccessForOwnerOrCollaborator(r, user.ID, caseID) {
			continue
		}
		items = append(items, map[string]any{"id": id, "documentId": documentID, "versionId": versionID, "provider": provider, "providerFileId": providerID, "purpose": purpose, "expiresAt": expires, "createdAt": created})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *API) deleteExternalFile(w http.ResponseWriter, r *http.Request) {
	fileID, err := uuid.Parse(chi.URLParam(r, "fileID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid external file id")
		return
	}
	user, _ := currentUser(r.Context())
	var provider, providerFileID string
	var caseID uuid.UUID
	if err := a.DB.QueryRow(r.Context(), `SELECT f.provider,f.provider_file_id,d.case_id FROM ai_external_files f JOIN document_versions v ON v.id=f.document_version_id JOIN documents d ON d.id=v.document_id WHERE f.id=$1 AND f.user_id=$2 AND f.deleted_at IS NULL`, fileID, user.ID).Scan(&provider, &providerFileID, &caseID); err != nil {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "external file not found")
		return
	}
	if !a.caseAccessForOwnerOrCollaborator(r, user.ID, caseID) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "external file not found")
		return
	}
	if provider == "deepseek" {
		baseURL, apiKey, credentialErr := a.deepSeekCredential(r.Context(), user.ID)
		if credentialErr != nil || apiKey == "" {
			writeError(w, r, http.StatusServiceUnavailable, "AI_NOT_CONFIGURED", "DeepSeek credential is not configured")
			return
		}
		request, requestErr := http.NewRequestWithContext(r.Context(), http.MethodDelete, baseURL+"/files/"+url.PathEscape(providerFileID), nil)
		if requestErr != nil {
			writeServerError(w, r, requestErr)
			return
		}
		request.Header.Set("Authorization", "Bearer "+apiKey)
		response, requestErr := externalHTTPClient(30 * time.Second).Do(request)
		if requestErr != nil {
			writeError(w, r, http.StatusBadGateway, "DEEPSEEK_FILES_FAILED", requestErr.Error())
			return
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		if response.StatusCode >= 300 && response.StatusCode != http.StatusNotFound {
			writeError(w, r, http.StatusBadGateway, "DEEPSEEK_FILES_FAILED", "DeepSeek rejected file deletion")
			return
		}
	}
	if _, err := a.DB.Exec(r.Context(), `UPDATE ai_external_files SET deleted_at=now() WHERE id=$1 AND user_id=$2`, fileID, user.ID); err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "delete", "ai_external_file", &fileID, nil)
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) getDocumentAIJob(w http.ResponseWriter, r *http.Request) {
	jobID, err := uuid.Parse(chi.URLParam(r, "jobID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid document AI job id")
		return
	}
	user, _ := currentUser(r.Context())
	var documentID, versionID, caseID uuid.UUID
	var kind, purpose, provider, status string
	var result json.RawMessage
	var errorMessage string
	var created, completed *time.Time
	err = a.DB.QueryRow(r.Context(), `SELECT j.document_id,j.document_version_id,d.case_id,j.kind,j.purpose,j.provider,j.status,coalesce(j.result,'{}'::jsonb),coalesce(j.error_message,''),j.created_at,j.completed_at FROM document_ai_jobs j JOIN documents d ON d.id=j.document_id WHERE j.id=$1 AND j.owner_id=$2`, jobID, user.ID).Scan(&documentID, &versionID, &caseID, &kind, &purpose, &provider, &status, &result, &errorMessage, &created, &completed)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "document AI job not found")
		return
	}
	if !a.caseAccessForOwnerOrCollaborator(r, user.ID, caseID) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "document AI job not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": jobID, "documentId": documentID, "versionId": versionID, "kind": kind, "purpose": purpose, "provider": provider, "status": status, "result": result, "errorMessage": errorMessage, "createdAt": created, "completedAt": completed})
}

func (a *API) ocrDocument(w http.ResponseWriter, r *http.Request) {
	documentID, err := uuid.Parse(chi.URLParam(r, "documentID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid document id")
		return
	}
	user, _ := currentUser(r.Context())
	var input struct {
		Purpose   string `json:"purpose"`
		Confirmed bool   `json:"confirmed"`
	}
	if err := decodeJSON(r, &input); err != nil || !input.Confirmed {
		writeError(w, r, http.StatusBadRequest, "EXTERNAL_CONFIRMATION_REQUIRED", "explicit confirmation is required before OCR")
		return
	}
	if input.Purpose == "" {
		input.Purpose = "text_recognition"
	}
	if input.Purpose != "text_recognition" && input.Purpose != "rich_layout_recognition" {
		writeError(w, r, http.StatusBadRequest, "INVALID_PURPOSE", "unsupported OCR purpose")
		return
	}
	var caseID, versionID uuid.UUID
	var ownerID uuid.UUID
	var scanStatus string
	err = a.DB.QueryRow(r.Context(), `SELECT d.case_id,v.id,d.owner_id,v.scan_status FROM documents d JOIN LATERAL(SELECT * FROM document_versions WHERE document_id=d.id ORDER BY version_number DESC LIMIT 1)v ON true WHERE d.id=$1 AND d.deleted_at IS NULL`, documentID).Scan(&caseID, &versionID, &ownerID, &scanStatus)
	if err != nil || ownerID != user.ID {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "document not found")
		return
	}
	active, activeErr := a.isUserActive(r.Context(), user.ID)
	if activeErr != nil {
		writeServerError(w, r, activeErr)
		return
	}
	if !active {
		writeError(w, r, http.StatusUnauthorized, "UNAUTHENTICATED", "account is disabled")
		return
	}
	if !a.caseAccessForOwnerOrCollaborator(r, user.ID, caseID) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "document not found")
		return
	}
	if scanStatus != "passed" {
		writeError(w, r, http.StatusConflict, "DOCUMENT_SCAN_REQUIRED", "document scan has not passed")
		return
	}
	var jobID, queueID uuid.UUID
	tx, err := a.DB.Begin(r.Context())
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	err = tx.QueryRow(r.Context(), `INSERT INTO document_ai_jobs(owner_id,document_id,document_version_id,kind,purpose) VALUES($1,$2,$3,'ocr',$4) ON CONFLICT (document_version_id,purpose) WHERE status IN ('queued','running') DO NOTHING RETURNING id`, user.ID, documentID, versionID, input.Purpose).Scan(&jobID)
	if err != nil {
		if err == pgx.ErrNoRows {
			writeError(w, r, http.StatusConflict, "OCR_ALREADY_RUNNING", "an OCR job is already queued or running")
			return
		}
		writeServerError(w, r, err)
		return
	}
	if err = tx.QueryRow(r.Context(), `INSERT INTO jobs(kind,owner_id,payload) VALUES('document_ocr',$1,$2) RETURNING id`, user.ID, mustJSON(map[string]any{"jobId": jobID})).Scan(&queueID); err != nil {
		writeServerError(w, r, err)
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "create", "document_ai_job", &jobID, map[string]any{"document_id": documentID, "kind": "ocr"})
	writeJSON(w, http.StatusAccepted, map[string]any{"id": jobID, "jobId": queueID, "status": "queued"})
}

func (a *API) runDocumentOCRJob(ctx context.Context, payload []byte) error {
	var input struct {
		JobID uuid.UUID `json:"jobId"`
	}
	if err := json.Unmarshal(payload, &input); err != nil {
		return err
	}
	var ownerID, documentID, versionID, caseID uuid.UUID
	var purpose, storageKey, filename, scanStatus, jobStatus string
	if err := a.DB.QueryRow(ctx, `SELECT j.owner_id,j.document_id,j.document_version_id,d.case_id,j.purpose,v.storage_key,v.original_filename,v.scan_status,j.status FROM document_ai_jobs j JOIN document_versions v ON v.id=j.document_version_id JOIN documents d ON d.id=j.document_id WHERE j.id=$1`, input.JobID).Scan(&ownerID, &documentID, &versionID, &caseID, &purpose, &storageKey, &filename, &scanStatus, &jobStatus); err != nil {
		return err
	}
	active, activeErr := a.isUserActive(ctx, ownerID)
	if activeErr != nil {
		return activeErr
	}
	if !active {
		_, _ = a.DB.Exec(ctx, `UPDATE document_ai_jobs SET status='failed',error_message='the account is disabled',completed_at=now() WHERE id=$1`, input.JobID)
		return nil
	}
	if jobStatus != "queued" {
		return nil
	}
	var claimed bool
	if err := a.DB.QueryRow(ctx, `UPDATE document_ai_jobs SET status='running' WHERE id=$1 AND status='queued' RETURNING true`, input.JobID).Scan(&claimed); err != nil {
		if err == pgx.ErrNoRows {
			return nil
		}
		return err
	}
	allowed, accessErr := a.canAccessCase(ctx, ownerID, caseID)
	if accessErr != nil || !allowed {
		message := "case collaboration was revoked before OCR"
		if accessErr != nil {
			message = accessErr.Error()
		}
		_, _ = a.DB.Exec(ctx, `UPDATE document_ai_jobs SET status='failed',error_message=$1,completed_at=now() WHERE id=$2`, message, input.JobID)
		return fmt.Errorf("%s", message)
	}
	if scanStatus != "passed" {
		message := "document scan has not passed"
		_, _ = a.DB.Exec(ctx, `UPDATE document_ai_jobs SET status='failed',error_message=$1,completed_at=now() WHERE id=$2`, message, input.JobID)
		return fmt.Errorf("%s", message)
	}
	baseURL, key, err := a.deepSeekCredential(ctx, ownerID)
	if err != nil || key == "" {
		if err == nil {
			err = fmt.Errorf("DeepSeek credential is not configured")
		}
		return err
	}
	allowed, accessErr = a.canAccessCase(ctx, ownerID, caseID)
	if accessErr != nil || !allowed {
		message := "case collaboration was revoked before sending document to DeepSeek"
		if accessErr != nil {
			message = accessErr.Error()
		}
		_, _ = a.DB.Exec(ctx, `UPDATE document_ai_jobs SET status='failed',error_message=$1,completed_at=now() WHERE id=$2`, message, input.JobID)
		return fmt.Errorf("%s", message)
	}
	path, err := safeExistingStoragePath(a.Config.FileStorageDir, storageKey)
	if err != nil {
		return fmt.Errorf("unsafe document storage path")
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	result, err := callDeepSeekOCR(ctx, baseURL+"/v1/tools/ocr", key, purpose, filename, file)
	if err != nil {
		_, _ = a.DB.Exec(ctx, `UPDATE document_ai_jobs SET status='failed',error_message=$1,completed_at=now() WHERE id=$2`, err.Error(), input.JobID)
		return err
	}
	_, err = a.DB.Exec(ctx, `UPDATE document_ai_jobs SET status='completed',result=$1,completed_at=now() WHERE id=$2 AND status='running'`, result, input.JobID)
	return err
}

func callDeepSeekOCR(ctx context.Context, endpoint, key, purpose, filename string, reader io.Reader) (json.RawMessage, error) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("purpose", purpose); err != nil {
		return nil, err
	}
	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		return nil, err
	}
	if _, err := io.Copy(part, reader); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	resp, err := externalHTTPClient(3 * time.Minute).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 20<<20))
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("DeepSeek OCR HTTP %d: %s", resp.StatusCode, string(data))
	}
	return json.RawMessage(data), nil
}

func callDeepSeekASR(ctx context.Context, endpoint, key, filename string, reader io.Reader) (deepSeekASRResponse, error) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		return deepSeekASRResponse{}, err
	}
	if _, err := io.Copy(part, reader); err != nil {
		return deepSeekASRResponse{}, err
	}
	if err := writer.Close(); err != nil {
		return deepSeekASRResponse{}, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &body)
	if err != nil {
		return deepSeekASRResponse{}, err
	}
	request.Header.Set("Authorization", "Bearer "+key)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response, err := externalHTTPClient(10 * time.Minute).Do(request)
	if err != nil {
		return deepSeekASRResponse{}, err
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(response.Body, 2<<20))
	if response.StatusCode >= 300 {
		return deepSeekASRResponse{}, fmt.Errorf("DeepSeek ASR HTTP %d: %s", response.StatusCode, string(data))
	}
	var result deepSeekASRResponse
	if err := json.Unmarshal(data, &result); err != nil {
		return deepSeekASRResponse{}, err
	}
	if result.Text == "" {
		return deepSeekASRResponse{}, fmt.Errorf("DeepSeek ASR returned empty transcript")
	}
	return result, nil
}
