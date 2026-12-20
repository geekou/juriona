package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// StartWorkers starts the persistent PostgreSQL-backed worker loop. Job
// ownership is claimed with FOR UPDATE SKIP LOCKED, so a second API instance
// can safely run the same loop later.
func (a *API) StartWorkers(ctx context.Context) {
	a.workerOnce.Do(func() { go a.workerLoop(ctx) })
}

func (a *API) workerLoop(ctx context.Context) {
	ticker := time.NewTicker(750 * time.Millisecond)
	cleanupTicker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()
	defer cleanupTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := a.claimOneJob(ctx); err != nil {
				a.Logger.Error("claim background job", "error", err)
			}
		case <-cleanupTicker.C:
			if err := a.cleanupExpiredExternalFiles(ctx); err != nil {
				a.Logger.Error("cleanup expired external files", "error", err)
			}
			if err := a.cleanupRetainedAudio(ctx); err != nil {
				a.Logger.Error("cleanup retained audio", "error", err)
			}
		}
	}
}

func (a *API) claimOneJob(ctx context.Context) error {
	tx, err := a.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var id uuid.UUID
	var kind string
	var payload []byte
	var leaseToken = uuid.New()
	err = tx.QueryRow(ctx, `SELECT id,kind,payload FROM jobs WHERE (status='queued' AND available_at<=now()) OR (status='running' AND locked_at<now()-interval '30 minutes') ORDER BY created_at FOR UPDATE SKIP LOCKED LIMIT 1`).Scan(&id, &kind, &payload)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE jobs SET status='running',locked_at=now(),lease_token=$2,attempts=attempts+1,error_message=NULL WHERE id=$1`, id, leaseToken); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	go a.runJob(ctx, id, leaseToken, kind, payload)
	return nil
}

func (a *API) runJob(ctx context.Context, jobID, leaseToken uuid.UUID, kind string, payload []byte) {
	jobCtx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	workCtx, stopHeartbeat := context.WithCancel(jobCtx)
	defer stopHeartbeat()
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-workCtx.Done():
				return
			case <-ticker.C:
				var renewed bool
				if err := a.DB.QueryRow(workCtx, `UPDATE jobs SET locked_at=now() WHERE id=$1 AND lease_token=$2 AND status='running' RETURNING true`, jobID, leaseToken).Scan(&renewed); err != nil || !renewed {
					stopHeartbeat()
					return
				}
			}
		}
	}()
	var err error
	switch kind {
	case "export":
		err = a.runExportJob(workCtx, payload)
	case "transcription":
		err = a.runTranscriptionJob(workCtx, payload)
	case "backup":
		err = a.runBackupJob(workCtx, payload)
	case "restore":
		err = a.runRestoreJob(workCtx, payload)
	case "file_scan":
		err = a.runFileScanJob(workCtx, payload)
	case "document_ocr":
		err = a.runDocumentOCRJob(workCtx, payload)
	default:
		err = fmt.Errorf("unknown job kind %q", kind)
	}
	finalCtx := workCtx
	var finalCancel context.CancelFunc
	if workCtx.Err() != nil {
		finalCtx, finalCancel = context.WithTimeout(context.Background(), 10*time.Second)
		defer finalCancel()
	}
	if err != nil {
		var status string
		_ = a.DB.QueryRow(finalCtx, `UPDATE jobs SET status=CASE WHEN attempts<3 THEN 'queued' ELSE 'failed' END,error_message=$1,available_at=now()+interval '5 seconds' WHERE id=$2 AND lease_token=$3 RETURNING status`, err.Error(), jobID, leaseToken).Scan(&status)
		if status == "failed" {
			a.markResourceJobFailed(finalCtx, kind, payload, err.Error())
		}
		return
	}
	_, _ = a.DB.Exec(finalCtx, `UPDATE jobs SET status='completed',completed_at=now() WHERE id=$1 AND lease_token=$2`, jobID, leaseToken)
}

func (a *API) markResourceJobFailed(ctx context.Context, kind string, payload []byte, message string) {
	switch kind {
	case "export":
		var value struct {
			ExportID uuid.UUID `json:"exportId"`
		}
		if json.Unmarshal(payload, &value) == nil {
			_, _ = a.DB.Exec(ctx, `UPDATE export_tasks SET status='failed',error_message=$1,completed_at=now() WHERE id=$2`, message, value.ExportID)
		}
	case "transcription":
		var value struct {
			TranscriptionID uuid.UUID `json:"transcriptionId"`
		}
		if json.Unmarshal(payload, &value) == nil {
			_, _ = a.DB.Exec(ctx, `UPDATE transcriptions SET status='failed',error_message=$1,updated_at=now() WHERE id=$2`, message, value.TranscriptionID)
		}
	case "backup":
		var value struct {
			BackupID uuid.UUID `json:"backupId"`
		}
		if json.Unmarshal(payload, &value) == nil {
			_, _ = a.DB.Exec(ctx, `UPDATE backup_runs SET status='failed',error_message=$1,completed_at=now() WHERE id=$2`, message, value.BackupID)
		}
	case "restore":
		var value struct {
			RestoreID uuid.UUID `json:"restoreId"`
		}
		if json.Unmarshal(payload, &value) == nil {
			_, _ = a.DB.Exec(ctx, `UPDATE restore_runs SET status='failed',error_message=$1,completed_at=now() WHERE id=$2`, message, value.RestoreID)
		}
	case "file_scan":
		var value struct {
			VersionID uuid.UUID `json:"versionId"`
		}
		if json.Unmarshal(payload, &value) == nil {
			_, _ = a.DB.Exec(ctx, `UPDATE file_scans SET status='failed',result=$1,completed_at=now() WHERE document_version_id=$2`, message, value.VersionID)
			_, _ = a.DB.Exec(ctx, `UPDATE document_versions SET scan_status='failed' WHERE id=$1`, value.VersionID)
		}
	case "document_ocr":
		var value struct {
			JobID uuid.UUID `json:"jobId"`
		}
		if json.Unmarshal(payload, &value) == nil {
			_, _ = a.DB.Exec(ctx, `UPDATE document_ai_jobs SET status='failed',error_message=$1,completed_at=now() WHERE id=$2`, message, value.JobID)
		}
	}
}

func (a *API) cleanupExpiredExternalFiles(ctx context.Context) error {
	rows, err := a.DB.Query(ctx, `SELECT id,user_id,provider,provider_file_id FROM ai_external_files WHERE deleted_at IS NULL AND expires_at IS NOT NULL AND expires_at<=now() LIMIT 50`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, userID uuid.UUID
		var provider, providerFileID string
		if err := rows.Scan(&id, &userID, &provider, &providerFileID); err != nil {
			return err
		}
		if provider != "deepseek" {
			continue
		}
		baseURL, apiKey, err := a.deepSeekCredential(ctx, userID)
		if err != nil || apiKey == "" {
			continue
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodDelete, baseURL+"/files/"+url.PathEscape(providerFileID), nil)
		if err != nil {
			continue
		}
		request.Header.Set("Authorization", "Bearer "+apiKey)
		response, err := (&http.Client{Timeout: 15 * time.Second}).Do(request)
		if err != nil {
			continue
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		if response.StatusCode >= 200 && response.StatusCode < 300 || response.StatusCode == http.StatusNotFound {
			_, _ = a.DB.Exec(ctx, `UPDATE ai_external_files SET deleted_at=now() WHERE id=$1`, id)
		}
	}
	return rows.Err()
}

func (a *API) cleanupRetainedAudio(ctx context.Context) error {
	rows, err := a.DB.Query(ctx, `SELECT id,audio_storage_key FROM transcriptions WHERE original_retained_until IS NOT NULL AND original_retained_until<=now() AND status IN ('completed','failed','expired') LIMIT 50`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var storageKey string
		if err := rows.Scan(&id, &storageKey); err != nil {
			return err
		}
		path := filepath.Join(a.Config.FileStorageDir, filepath.FromSlash(storageKey))
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			continue
		}
		_, _ = a.DB.Exec(ctx, `UPDATE transcriptions SET original_retained_until=NULL,updated_at=now() WHERE id=$1`, id)
	}
	return rows.Err()
}

func (a *API) getJob(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "jobID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid job id")
		return
	}
	user, _ := currentUser(r.Context())
	var kind, status, errorMessage string
	var attempts int
	var created, completed *time.Time
	err = a.DB.QueryRow(r.Context(), `SELECT kind,status,attempts,coalesce(error_message,''),created_at,completed_at FROM jobs WHERE id=$1 AND (owner_id=$2 OR $2 IN (SELECT id FROM users WHERE role='admin'))`, id, user.ID).Scan(&kind, &status, &attempts, &errorMessage, &created, &completed)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "job not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "kind": kind, "status": status, "attempts": attempts, "errorMessage": errorMessage, "createdAt": created, "completedAt": completed})
}

func (a *API) createExport(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	var input struct {
		ExportType string         `json:"exportType"`
		Filters    map[string]any `json:"filters"`
	}
	if err := decodeJSON(r, &input); err != nil || input.ExportType == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "exportType is required")
		return
	}
	if input.Filters == nil {
		input.Filters = map[string]any{}
	}
	var id, jobID uuid.UUID
	tx, err := a.DB.Begin(r.Context())
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	err = tx.QueryRow(r.Context(), `INSERT INTO export_tasks(owner_id,export_type,filters) VALUES($1,$2,$3) RETURNING id`, user.ID, input.ExportType, mustJSON(input.Filters)).Scan(&id)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	err = tx.QueryRow(r.Context(), `INSERT INTO jobs(kind,owner_id,payload) VALUES('export',$1,$2) RETURNING id`, user.ID, mustJSON(map[string]any{"exportId": id})).Scan(&jobID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "create", "export", &id, map[string]any{"job_id": jobID, "type": input.ExportType})
	writeJSON(w, http.StatusAccepted, map[string]any{"id": id, "jobId": jobID, "status": "queued"})
}

func (a *API) listExports(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	rows, err := a.DB.Query(r.Context(), `SELECT id,export_type,status,filters,expires_at,created_at,completed_at,coalesce(error_message,'') FROM export_tasks WHERE owner_id=$1 ORDER BY created_at DESC LIMIT 100`, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id uuid.UUID
		var kind, status string
		var filters []byte
		var expires, created, completed *time.Time
		var errorMessage *string
		if err := rows.Scan(&id, &kind, &status, &filters, &expires, &created, &completed, &errorMessage); err != nil {
			writeServerError(w, r, err)
			return
		}
		items = append(items, map[string]any{"id": id, "exportType": kind, "status": status, "filters": json.RawMessage(filters), "expiresAt": expires, "createdAt": created, "completedAt": completed, "errorMessage": errorMessage})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *API) getExport(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "exportID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid export id")
		return
	}
	user, _ := currentUser(r.Context())
	var status, kind, errorMessage string
	var path *string
	var expires, created, completed *time.Time
	err = a.DB.QueryRow(r.Context(), `SELECT status,export_type,file_path,coalesce(error_message,''),expires_at,created_at,completed_at FROM export_tasks WHERE id=$1 AND owner_id=$2`, id, user.ID).Scan(&status, &kind, &path, &errorMessage, &expires, &created, &completed)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "export not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "status": status, "exportType": kind, "filePath": path, "errorMessage": errorMessage, "expiresAt": expires, "createdAt": created, "completedAt": completed})
}

func (a *API) downloadExport(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "exportID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid export id")
		return
	}
	user, _ := currentUser(r.Context())
	var path, kind string
	var expires time.Time
	err = a.DB.QueryRow(r.Context(), `SELECT file_path,export_type,expires_at FROM export_tasks WHERE id=$1 AND owner_id=$2 AND status='completed'`, id, user.ID).Scan(&path, &kind, &expires)
	if err != nil || path == "" || time.Now().After(expires) {
		writeError(w, r, http.StatusNotFound, "EXPORT_NOT_AVAILABLE", "export is not available")
		return
	}
	file, err := os.Open(path)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "EXPORT_NOT_AVAILABLE", "export file is not available")
		return
	}
	defer file.Close()
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%s-%s.csv", kind, id))
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, filepath.Base(path), time.Time{}, file)
}

func (a *API) runExportJob(ctx context.Context, payload []byte) error {
	var input struct {
		ExportID uuid.UUID `json:"exportId"`
	}
	if err := json.Unmarshal(payload, &input); err != nil {
		return err
	}
	var ownerID uuid.UUID
	var kind string
	var filters []byte
	if err := a.DB.QueryRow(ctx, `SELECT owner_id,export_type,filters FROM export_tasks WHERE id=$1`, input.ExportID).Scan(&ownerID, &kind, &filters); err != nil {
		return err
	}
	path := filepath.Join(a.Config.FileStorageDir, "exports", input.ExportID.String()+".csv")
	if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
		return err
	}
	file, err := os.Create(path)
	if err != nil {
		return err
	}
	defer file.Close()
	writer := csv.NewWriter(file)
	switch kind {
	case "financial_entries":
		if err := writer.Write([]string{"id", "case_id", "entry_type", "amount", "currency", "occurred_on", "category", "description"}); err != nil {
			return err
		}
		rows, e := a.DB.Query(ctx, `SELECT id,coalesce(case_id::text,''),entry_type,amount_minor,currency,occurred_on,category,coalesce(description,'') FROM financial_entries WHERE owner_id=$1 AND deleted_at IS NULL ORDER BY occurred_on DESC`, ownerID)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var id uuid.UUID
			var caseID, entryType, currency, category, description string
			var amount int64
			var date time.Time
			if e := rows.Scan(&id, &caseID, &entryType, &amount, &currency, &date, &category, &description); e != nil {
				return e
			}
			if e := writer.Write([]string{id.String(), caseID, entryType, formatAmountMinor(amount), currency, date.Format("2006-01-02"), category, description}); e != nil {
				return e
			}
		}
	default:
		if err := writer.Write([]string{"id", "title", "status", "updated_at"}); err != nil {
			return err
		}
		rows, e := a.DB.Query(ctx, `SELECT id,title,status,updated_at FROM cases WHERE owner_id=$1 AND deleted_at IS NULL ORDER BY updated_at DESC`, ownerID)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var id uuid.UUID
			var title, status string
			var updated time.Time
			if e := rows.Scan(&id, &title, &status, &updated); e != nil {
				return e
			}
			if e := writer.Write([]string{id.String(), title, status, updated.Format(time.RFC3339)}); e != nil {
				return e
			}
		}
	}
	writer.Flush()
	if err := writer.Error(); err != nil {
		return err
	}
	sum := sha256.New()
	check, err := os.Open(path)
	if err != nil {
		return err
	}
	_, err = io.Copy(sum, check)
	check.Close()
	if err != nil {
		return err
	}
	_, err = a.DB.Exec(ctx, `UPDATE export_tasks SET status='completed',file_path=$1,completed_at=now() WHERE id=$2`, path, input.ExportID)
	_ = filters
	return err
}

func (a *API) createTranscription(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	if err := r.ParseMultipartForm(a.Config.MaxUploadBytes); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_MULTIPART", "multipart form is invalid")
		return
	}
	if !strings.EqualFold(r.FormValue("confirmed"), "true") {
		writeError(w, r, http.StatusBadRequest, "EXTERNAL_CONFIRMATION_REQUIRED", "explicit confirmation is required before sending audio to DeepSeek")
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "FILE_REQUIRED", "file is required")
		return
	}
	defer file.Close()
	const maxASRBytes = 8 << 20
	if header.Size > maxASRBytes {
		writeError(w, r, http.StatusRequestEntityTooLarge, "FILE_TOO_LARGE", "DeepSeek ASR accepts audio files up to 8 MiB")
		return
	}
	filename := strings.ToLower(header.Filename)
	contentType := strings.ToLower(strings.Split(header.Header.Get("Content-Type"), ";")[0])
	if !strings.HasSuffix(filename, ".wav") && !strings.HasSuffix(filename, ".ogg") && !strings.HasSuffix(filename, ".opus") && contentType != "audio/wav" && contentType != "audio/x-wav" && contentType != "audio/ogg" && contentType != "audio/opus" && contentType != "application/ogg" {
		writeError(w, r, http.StatusUnsupportedMediaType, "UNSUPPORTED_AUDIO", "DeepSeek ASR accepts WAV or Ogg Opus audio")
		return
	}
	id := uuid.New()
	path := pathForStorage(a.Config.FileStorageDir, id)
	if err := ensureStoragePath(path); err != nil {
		writeServerError(w, r, err)
		return
	}
	dst, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0640)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	hash := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(dst, hash), io.LimitReader(file, maxASRBytes+1))
	closeErr := dst.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(path)
		writeError(w, r, http.StatusInternalServerError, "UPLOAD_FAILED", "failed to store audio")
		return
	}
	if written > maxASRBytes {
		_ = os.Remove(path)
		writeError(w, r, http.StatusRequestEntityTooLarge, "FILE_TOO_LARGE", "DeepSeek ASR accepts audio files up to 8 MiB")
		return
	}
	if err := validateAudioFile(path, filename, contentType); err != nil {
		_ = os.Remove(path)
		writeError(w, r, http.StatusUnsupportedMediaType, "UNSUPPORTED_AUDIO", err.Error())
		return
	}
	var caseID *uuid.UUID
	if value := r.FormValue("caseId"); value != "" {
		parsed, e := uuid.Parse(value)
		if e != nil || !a.caseAccessForOwnerOrCollaborator(r, user.ID, parsed) {
			_ = os.Remove(path)
			writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "case not found")
			return
		}
		caseID = &parsed
	}
	var transcriptionID, jobID uuid.UUID
	tx, err := a.DB.Begin(r.Context())
	if err != nil {
		_ = os.Remove(path)
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	err = tx.QueryRow(r.Context(), `INSERT INTO transcriptions(owner_id,case_id,audio_storage_key,audio_sha256,provider,status,original_retained_until) VALUES($1,$2,$3,$4,'deepseek','queued',now()+interval '7 days') RETURNING id`, user.ID, caseID, filepath.ToSlash(filepath.Join(id.String()[:2], id.String())), hex.EncodeToString(hash.Sum(nil))).Scan(&transcriptionID)
	if err != nil {
		_ = os.Remove(path)
		writeServerError(w, r, err)
		return
	}
	err = tx.QueryRow(r.Context(), `INSERT INTO jobs(kind,owner_id,payload) VALUES('transcription',$1,$2) RETURNING id`, user.ID, mustJSON(map[string]any{"transcriptionId": transcriptionID, "filename": safeFilename(header.Filename)})).Scan(&jobID)
	if err != nil {
		_ = os.Remove(path)
		writeServerError(w, r, err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		_ = os.Remove(path)
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "create", "transcription", &transcriptionID, nil)
	writeJSON(w, http.StatusAccepted, map[string]any{"id": transcriptionID, "jobId": jobID, "status": "queued"})
}

func (a *API) listTranscriptions(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	rows, err := a.DB.Query(r.Context(), `SELECT id,case_id,provider,status,coalesce(transcript,''),external_sent,created_at,updated_at,coalesce(error_message,'') FROM transcriptions WHERE owner_id=$1 ORDER BY created_at DESC LIMIT 100`, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id uuid.UUID
		var caseID *uuid.UUID
		var provider, status, transcript, errorMessage string
		var external bool
		var created, updated time.Time
		if err := rows.Scan(&id, &caseID, &provider, &status, &transcript, &external, &created, &updated, &errorMessage); err != nil {
			writeServerError(w, r, err)
			return
		}
		if caseID != nil && !a.caseAccessForOwnerOrCollaborator(r, user.ID, *caseID) {
			continue
		}
		items = append(items, map[string]any{"id": id, "caseId": caseID, "provider": provider, "status": status, "transcript": transcript, "externalSent": external, "createdAt": created, "updatedAt": updated, "errorMessage": errorMessage})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *API) getTranscription(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "transcriptionID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid transcription id")
		return
	}
	user, _ := currentUser(r.Context())
	var caseID *uuid.UUID
	var provider, status, transcript, errorMessage string
	var external bool
	var created, updated time.Time
	err = a.DB.QueryRow(r.Context(), `SELECT case_id,provider,status,coalesce(transcript,''),external_sent,created_at,updated_at,coalesce(error_message,'') FROM transcriptions WHERE id=$1 AND owner_id=$2`, id, user.ID).Scan(&caseID, &provider, &status, &transcript, &external, &created, &updated, &errorMessage)
	if err != nil || (caseID != nil && !a.caseAccessForOwnerOrCollaborator(r, user.ID, *caseID)) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "transcription not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "caseId": caseID, "provider": provider, "status": status, "transcript": transcript, "externalSent": external, "createdAt": created, "updatedAt": updated, "errorMessage": errorMessage})
}

func (a *API) updateTranscription(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "transcriptionID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid transcription id")
		return
	}
	user, _ := currentUser(r.Context())
	var caseID *uuid.UUID
	if err := a.DB.QueryRow(r.Context(), `SELECT case_id FROM transcriptions WHERE id=$1 AND owner_id=$2`, id, user.ID).Scan(&caseID); err != nil {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "transcription not found")
		return
	}
	if caseID != nil && !a.caseAccessForOwnerOrCollaborator(r, user.ID, *caseID) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "transcription not found")
		return
	}
	var input struct {
		Transcript string `json:"transcript"`
	}
	if err := decodeJSON(r, &input); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "transcript is required")
		return
	}
	res, err := a.DB.Exec(r.Context(), `UPDATE transcriptions SET transcript=$1,updated_at=now() WHERE id=$2 AND owner_id=$3 AND status IN ('completed','failed')`, input.Transcript, id, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if res.RowsAffected() == 0 {
		writeError(w, r, http.StatusConflict, "TRANSCRIPTION_NOT_EDITABLE", "transcription is not completed")
		return
	}
	a.audit(r.Context(), &user.ID, "update", "transcription", &id, nil)
	writeJSON(w, http.StatusOK, map[string]any{"id": id})
}

func (a *API) saveTranscription(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "transcriptionID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid transcription id")
		return
	}
	user, _ := currentUser(r.Context())
	var input struct {
		CaseID  *uuid.UUID `json:"caseId"`
		EventID *uuid.UUID `json:"eventId"`
	}
	if err := decodeJSON(r, &input); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "caseId or eventId is required")
		return
	}
	if input.CaseID == nil && input.EventID == nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "caseId or eventId is required")
		return
	}
	var transcript string
	var sourceCaseID *uuid.UUID
	err = a.DB.QueryRow(r.Context(), `SELECT case_id,transcript FROM transcriptions WHERE id=$1 AND owner_id=$2 AND status='completed'`, id, user.ID).Scan(&sourceCaseID, &transcript)
	if err != nil {
		writeError(w, r, http.StatusConflict, "TRANSCRIPTION_NOT_READY", "transcription is not ready")
		return
	}
	if sourceCaseID != nil && !a.caseAccessForOwnerOrCollaborator(r, user.ID, *sourceCaseID) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "transcription not found")
		return
	}
	if input.CaseID != nil && !a.caseAccessForOwnerOrCollaborator(r, user.ID, *input.CaseID) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "case not found")
		return
	}
	if input.EventID != nil {
		var eventCaseID *uuid.UUID
		if err = a.DB.QueryRow(r.Context(), `SELECT case_id FROM calendar_events WHERE id=$1 AND owner_id=$2`, *input.EventID, user.ID).Scan(&eventCaseID); err != nil {
			writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "event not found")
			return
		}
		if eventCaseID != nil && !a.caseAccessForOwnerOrCollaborator(r, user.ID, *eventCaseID) {
			writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "event not found")
			return
		}
		_, err = a.DB.Exec(r.Context(), `UPDATE calendar_events SET description=COALESCE(description,'')||E'\\n'||$1,updated_at=now() WHERE id=$2 AND owner_id=$3`, transcript, *input.EventID, user.ID)
	}
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "save", "transcription", &id, map[string]any{"case_id": input.CaseID, "event_id": input.EventID})
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "saved": true})
}

func (a *API) runTranscriptionJob(ctx context.Context, payload []byte) error {
	var input struct {
		TranscriptionID uuid.UUID `json:"transcriptionId"`
		Filename        string    `json:"filename"`
	}
	if err := json.Unmarshal(payload, &input); err != nil {
		return err
	}
	var ownerID uuid.UUID
	var caseID *uuid.UUID
	var storageKey, provider, status string
	if err := a.DB.QueryRow(ctx, `SELECT owner_id,case_id,audio_storage_key,provider,status FROM transcriptions WHERE id=$1`, input.TranscriptionID).Scan(&ownerID, &caseID, &storageKey, &provider, &status); err != nil {
		return err
	}
	if status != "queued" {
		return nil
	}
	if caseID != nil {
		allowed, accessErr := a.canAccessCase(ctx, ownerID, *caseID)
		if accessErr != nil || !allowed {
			message := "case collaboration was revoked before transcription"
			if accessErr != nil {
				message = accessErr.Error()
			}
			_, _ = a.DB.Exec(ctx, `UPDATE transcriptions SET status='failed',error_message=$1,updated_at=now() WHERE id=$2`, message, input.TranscriptionID)
			return fmt.Errorf("%s", message)
		}
	}
	if provider != "deepseek" {
		return fmt.Errorf("unsupported transcription provider %q", provider)
	}
	if _, err := a.DB.Exec(ctx, `UPDATE transcriptions SET status='running',updated_at=now() WHERE id=$1 AND status='queued'`, input.TranscriptionID); err != nil {
		return err
	}
	baseURL, apiKey, err := a.deepSeekCredential(ctx, ownerID)
	if err != nil || apiKey == "" {
		message := "DeepSeek ASR credential is not configured"
		if err != nil {
			message = err.Error()
		}
		_, _ = a.DB.Exec(ctx, `UPDATE transcriptions SET status='failed',error_message=$1,updated_at=now() WHERE id=$2`, message, input.TranscriptionID)
		return fmt.Errorf("%s", message)
	}
	if caseID != nil {
		allowed, accessErr := a.canAccessCase(ctx, ownerID, *caseID)
		if accessErr != nil || !allowed {
			message := "case collaboration was revoked before sending audio"
			if accessErr != nil {
				message = accessErr.Error()
			}
			_, _ = a.DB.Exec(ctx, `UPDATE transcriptions SET status='failed',error_message=$1,updated_at=now() WHERE id=$2`, message, input.TranscriptionID)
			return fmt.Errorf("%s", message)
		}
	}
	path := filepath.Join(a.Config.FileStorageDir, filepath.FromSlash(storageKey))
	file, err := os.Open(path)
	if err != nil {
		_, _ = a.DB.Exec(ctx, `UPDATE transcriptions SET status='failed',error_message=$1,updated_at=now() WHERE id=$2`, err.Error(), input.TranscriptionID)
		return err
	}
	defer file.Close()
	result, err := callDeepSeekASR(ctx, baseURL+"/v1/tools/asr", apiKey, input.Filename, file)
	if err != nil {
		_, _ = a.DB.Exec(ctx, `UPDATE transcriptions SET status='failed',error_message=$1,updated_at=now() WHERE id=$2`, err.Error(), input.TranscriptionID)
		return err
	}
	_, err = a.DB.Exec(ctx, `UPDATE transcriptions SET status='completed',transcript=$1,external_sent=true,error_message=NULL,updated_at=now() WHERE id=$2`, result.Text, input.TranscriptionID)
	return err
}

func (a *API) runFileScanJob(ctx context.Context, payload []byte) error {
	var input struct {
		VersionID uuid.UUID `json:"versionId"`
	}
	if err := json.Unmarshal(payload, &input); err != nil {
		return err
	}
	var scanClaimed bool
	if err := a.DB.QueryRow(ctx, `UPDATE file_scans SET status='running' WHERE document_version_id=$1 AND status='queued' RETURNING true`, input.VersionID).Scan(&scanClaimed); err != nil {
		if err == pgx.ErrNoRows {
			return nil
		}
		return err
	}
	if !scanClaimed {
		return nil
	}
	var storageKey, expectedHash, originalFilename, contentType string
	var expectedSize int64
	if err := a.DB.QueryRow(ctx, `SELECT storage_key,byte_size,sha256,original_filename,content_type FROM document_versions WHERE id=$1`, input.VersionID).Scan(&storageKey, &expectedSize, &expectedHash, &originalFilename, &contentType); err != nil {
		return err
	}
	path := filepath.Join(a.Config.FileStorageDir, filepath.FromSlash(storageKey))
	file, err := os.Open(path)
	if err != nil {
		_, _ = a.DB.Exec(ctx, `UPDATE file_scans SET status='failed',result=$1,completed_at=now() WHERE document_version_id=$2`, err.Error(), input.VersionID)
		_, _ = a.DB.Exec(ctx, `UPDATE document_versions SET scan_status='failed' WHERE id=$1`, input.VersionID)
		return err
	}
	hash := sha256.New()
	written, copyErr := io.Copy(hash, file)
	_ = file.Close()
	actualHash := hex.EncodeToString(hash.Sum(nil))
	if copyErr != nil || written != expectedSize || actualHash != expectedHash {
		message := "stored file failed integrity validation"
		if copyErr != nil {
			message = copyErr.Error()
		}
		_, _ = a.DB.Exec(ctx, `UPDATE file_scans SET status='failed',result=$1,completed_at=now() WHERE document_version_id=$2`, message, input.VersionID)
		_, _ = a.DB.Exec(ctx, `UPDATE document_versions SET scan_status='failed' WHERE id=$1`, input.VersionID)
		return fmt.Errorf("%s", message)
	}
	if err := validateStoredFileMIME(path, originalFilename, contentType); err != nil {
		_, _ = a.DB.Exec(ctx, `UPDATE file_scans SET status='failed',result=$1,completed_at=now() WHERE document_version_id=$2`, err.Error(), input.VersionID)
		_, _ = a.DB.Exec(ctx, `UPDATE document_versions SET scan_status='failed' WHERE id=$1`, input.VersionID)
		return err
	}
	_, err = a.DB.Exec(ctx, `UPDATE file_scans SET status='passed',completed_at=now(),result='basic MIME, size and SHA-256 validation passed' WHERE document_version_id=$1 AND status='running'`, input.VersionID)
	if err != nil {
		return err
	}
	_, err = a.DB.Exec(ctx, `UPDATE document_versions SET scan_status='passed' WHERE id=$1`, input.VersionID)
	return err
}

func validateStoredFileMIME(path, filename, declared string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	prefix := make([]byte, 512)
	read, err := file.Read(prefix)
	if err != nil && err != io.EOF {
		return err
	}
	detected := http.DetectContentType(prefix[:read])
	declaredBase, _, _ := mime.ParseMediaType(strings.ToLower(strings.TrimSpace(declared)))
	if declaredBase == "" {
		declaredBase = strings.ToLower(strings.TrimSpace(strings.Split(declared, ";")[0]))
	}
	detectedBase := strings.ToLower(strings.Split(detected, ";")[0])
	if detectedBase == "application/x-dosexec" || detectedBase == "application/x-executable" || detectedBase == "application/x-sh" || detectedBase == "text/x-shellscript" {
		return fmt.Errorf("file MIME type is not allowed: %s", detectedBase)
	}
	if declaredBase == "" || declaredBase == "application/octet-stream" || detectedBase == "application/octet-stream" || declaredBase == detectedBase {
		return nil
	}
	if strings.HasPrefix(declaredBase, "text/") && strings.HasPrefix(detectedBase, "text/") {
		return nil
	}
	extension := strings.ToLower(filepath.Ext(filename))
	if detectedBase == "application/zip" && (extension == ".docx" || extension == ".xlsx" || extension == ".pptx" || extension == ".odt" || extension == ".ods" || extension == ".odp") {
		return nil
	}
	return fmt.Errorf("file MIME type mismatch: declared %s, detected %s", declaredBase, detectedBase)
}

func validateAudioFile(path, filename, declared string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	prefix := make([]byte, 16)
	read, err := file.Read(prefix)
	if err != nil && err != io.EOF {
		return err
	}
	extension := strings.ToLower(filepath.Ext(filename))
	if extension == ".wav" || strings.Contains(strings.ToLower(declared), "audio/wav") || strings.Contains(strings.ToLower(declared), "audio/x-wav") {
		if read < 12 || string(prefix[:4]) != "RIFF" || string(prefix[8:12]) != "WAVE" {
			return fmt.Errorf("WAV header is invalid")
		}
		return nil
	}
	if extension == ".ogg" || extension == ".opus" || strings.Contains(strings.ToLower(declared), "audio/ogg") || strings.Contains(strings.ToLower(declared), "audio/opus") || strings.Contains(strings.ToLower(declared), "application/ogg") {
		if read < 4 || string(prefix[:4]) != "OggS" {
			return fmt.Errorf("Ogg header is invalid")
		}
		return nil
	}
	return fmt.Errorf("only WAV or Ogg Opus audio is supported")
}
