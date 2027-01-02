package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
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

func (a *API) listDocuments(w http.ResponseWriter, r *http.Request) {
	caseID, err := parseUUIDParam(r, "caseID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid case id")
		return
	}
	if !a.caseAccessOrNotFound(w, r, caseID) {
		return
	}
	user, _ := currentUser(r.Context())
	rows, err := a.DB.Query(r.Context(), `SELECT d.id,d.owner_id,d.folder_id,d.title,d.visibility,d.download_allowed,d.created_at,d.updated_at,v.id,v.version_number,v.original_filename,v.content_type,v.byte_size,v.sha256,v.scan_status,v.created_at FROM documents d LEFT JOIN LATERAL (SELECT * FROM document_versions WHERE document_id=d.id ORDER BY version_number DESC LIMIT 1) v ON true WHERE d.case_id=$1 AND d.deleted_at IS NULL AND (d.owner_id=$2 OR d.visibility='shared') ORDER BY d.updated_at DESC`, caseID, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id, ownerID uuid.UUID
		var title, visibility string
		var downloadAllowed bool
		var createdAt, updatedAt time.Time
		var folderID, versionID *uuid.UUID
		var versionNumber *int
		var filename, contentType *string
		var scanStatus *string
		var byteSize *int64
		var sha256sum *string
		var versionCreatedAt *time.Time
		if err := rows.Scan(&id, &ownerID, &folderID, &title, &visibility, &downloadAllowed, &createdAt, &updatedAt, &versionID, &versionNumber, &filename, &contentType, &byteSize, &sha256sum, &scanStatus, &versionCreatedAt); err != nil {
			writeServerError(w, r, err)
			return
		}
		var latestVersion map[string]any
		if versionCreatedAt != nil {
			*versionCreatedAt = versionCreatedAt.UTC()
			latestVersion = map[string]any{"id": versionID, "versionNumber": versionNumber, "filename": filename, "contentType": contentType, "byteSize": byteSize, "sha256": sha256sum, "scanStatus": scanStatus, "createdAt": versionCreatedAt, "uploadedAt": versionCreatedAt}
		}
		items = append(items, map[string]any{"id": id, "ownerId": ownerID, "folderId": folderID, "title": title, "visibility": visibility, "downloadAllowed": downloadAllowed, "createdAt": createdAt, "updatedAt": updatedAt, "uploadedAt": createdAt.UTC(), "latestUploadedAt": versionCreatedAt, "latestVersion": latestVersion})
	}
	if err := rows.Err(); err != nil {
		writeServerError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *API) uploadDocument(w http.ResponseWriter, r *http.Request) {
	caseID, err := parseUUIDParam(r, "caseID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid case id")
		return
	}
	if !a.caseAccessOrNotFound(w, r, caseID) {
		return
	}
	user, _ := currentUser(r.Context())
	if err := r.ParseMultipartForm(a.Config.MaxUploadBytes); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_MULTIPART", "multipart form is invalid")
		return
	}
	title := strings.TrimSpace(r.FormValue("title"))
	visibility := strings.TrimSpace(r.FormValue("visibility"))
	var folderID *uuid.UUID
	if raw := strings.TrimSpace(r.FormValue("folderId")); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid folder id")
			return
		}
		var exists bool
		if err := a.DB.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM document_folders WHERE case_id=$1 AND id=$2)`, caseID, id).Scan(&exists); err != nil {
			writeServerError(w, r, err)
			return
		}
		if !exists {
			writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "folder not found in this case")
			return
		}
		folderID = &id
	}
	if title == "" {
		title = "未命名文档"
	}
	if visibility == "" {
		visibility = "private"
	}
	downloadAllowed := r.FormValue("downloadAllowed") == "true"
	if visibility != "private" && visibility != "shared" {
		writeError(w, r, http.StatusBadRequest, "INVALID_VISIBILITY", "visibility must be private or shared")
		return
	}
	owner, err := a.isCaseOwner(r.Context(), user.ID, caseID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if !owner && visibility != "shared" {
		writeError(w, r, http.StatusForbidden, "ACTION_FORBIDDEN", "a collaborator can only add shared documents")
		return
	}
	if !owner {
		// A collaborator may make a document visible to the case, but the owner
		// controls whether the collaborator can download it.
		downloadAllowed = false
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "FILE_REQUIRED", "file is required")
		return
	}
	defer file.Close()
	if header.Size > a.Config.MaxUploadBytes {
		writeError(w, r, http.StatusRequestEntityTooLarge, "FILE_TOO_LARGE", "file exceeds upload limit")
		return
	}
	contentID := uuid.New()
	storagePath := pathForStorage(a.Config.FileStorageDir, contentID)
	if err := ensureStoragePath(storagePath); err != nil {
		writeServerError(w, r, err)
		return
	}
	destination, err := os.OpenFile(storagePath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o640)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	hash := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(destination, hash), io.LimitReader(file, a.Config.MaxUploadBytes+1))
	closeErr := destination.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(storagePath)
		if copyErr != nil {
			writeServerError(w, r, copyErr)
		} else {
			writeServerError(w, r, closeErr)
		}
		return
	}
	if written > a.Config.MaxUploadBytes {
		_ = os.Remove(storagePath)
		writeError(w, r, http.StatusRequestEntityTooLarge, "FILE_TOO_LARGE", "file exceeds upload limit")
		return
	}
	var documentID, versionID uuid.UUID
	var uploadedAt time.Time
	tx, err := a.DB.Begin(r.Context())
	if err != nil {
		_ = os.Remove(storagePath)
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	err = tx.QueryRow(r.Context(), `INSERT INTO documents(case_id,owner_id,title,visibility,download_allowed,folder_id) VALUES($1,$2,$3,$4,$5,$6) RETURNING id`, caseID, user.ID, title, visibility, downloadAllowed, folderID).Scan(&documentID)
	if err != nil {
		_ = os.Remove(storagePath)
		writeServerError(w, r, err)
		return
	}
	err = tx.QueryRow(r.Context(), `INSERT INTO document_versions(document_id,version_number,storage_key,original_filename,content_type,byte_size,sha256,uploaded_by,scan_status) VALUES($1,1,$2,$3,$4,$5,$6,$7,'pending') RETURNING id,created_at`, documentID, filepath.ToSlash(filepath.Join(contentID.String()[:2], contentID.String())), safeFilename(header.Filename), header.Header.Get("Content-Type"), written, hex.EncodeToString(hash.Sum(nil)), user.ID).Scan(&versionID, &uploadedAt)
	if err != nil {
		_ = os.Remove(storagePath)
		writeServerError(w, r, err)
		return
	}
	var scanJobID uuid.UUID
	if err = tx.QueryRow(r.Context(), `INSERT INTO file_scans(document_version_id,status) VALUES($1,'queued') RETURNING id`, versionID).Scan(&scanJobID); err != nil {
		_ = os.Remove(storagePath)
		writeServerError(w, r, err)
		return
	}
	var queueJobID uuid.UUID
	if err = tx.QueryRow(r.Context(), `INSERT INTO jobs(kind,owner_id,payload) VALUES('file_scan',$1,$2) RETURNING id`, user.ID, mustJSON(map[string]any{"versionId": versionID, "scanId": scanJobID})).Scan(&queueJobID); err != nil {
		_ = os.Remove(storagePath)
		writeServerError(w, r, err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		_ = os.Remove(storagePath)
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "create", "document", &documentID, map[string]any{"case_id": caseID, "version_id": versionID, "visibility": visibility})
	writeJSON(w, http.StatusCreated, map[string]any{"id": documentID, "versionId": versionID, "size": written, "uploadedAt": uploadedAt.UTC(), "sha256": hex.EncodeToString(hash.Sum(nil)), "scanStatus": "pending", "scanJobId": queueJobID})
}

func (a *API) saveTemplateToCase(w http.ResponseWriter, r *http.Request) {
	caseID, err := parseUUIDParam(r, "caseID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid case id")
		return
	}
	templateID, err := parseUUIDParam(r, "templateID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid template id")
		return
	}
	user, _ := currentUser(r.Context())
	if !a.caseAccessOrNotFound(w, r, caseID) {
		return
	}
	var input struct {
		Title   string `json:"title"`
		Content string `json:"content"`
		Document *templateDocument `json:"document"`
	}
	if err := decodeJSON(r, &input); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "invalid template document body")
		return
	}
	input.Title = strings.TrimSpace(input.Title)
	if input.Title == "" || strings.ContainsAny(input.Title, "\r\n\x00") || len([]rune(input.Title)) > 200 {
		writeError(w, r, http.StatusBadRequest, "INVALID_DOCUMENT_TITLE", "title is required and limited to 200 characters")
		return
	}
	document, plainText, err := documentFromTemplateInput(input.Content, input.Document)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_DOCUMENT", err.Error())
		return
	}
	input.Document = document
	input.Content = plainText
	var templateVisible bool
	if err := a.DB.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM templates WHERE id=$1 AND ((owner_id IS NULL AND visibility='shared') OR (owner_id=$2 AND visibility='private')))`, templateID, user.ID).Scan(&templateVisible); err != nil {
		writeServerError(w, r, err)
		return
	}
	if !templateVisible {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "template not found")
		return
	}
	data, err := renderTemplateDOCX(input.Document)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_DOCUMENT", "could not generate the DOCX document")
		return
	}
	contentID := uuid.New()
	storagePath := pathForStorage(a.Config.FileStorageDir, contentID)
	if err := ensureStoragePath(storagePath); err != nil {
		writeServerError(w, r, err)
		return
	}
	file, err := os.OpenFile(storagePath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o640)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	written, writeErr := file.Write(data)
	if writeErr != nil || written != len(data) {
		_ = file.Close()
		_ = os.Remove(storagePath)
		if writeErr != nil {
			writeServerError(w, r, writeErr)
		} else {
			writeServerError(w, r, io.ErrShortWrite)
		}
		return
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(storagePath)
		writeServerError(w, r, err)
		return
	}
	hash := sha256.Sum256(data)
	ctx := r.Context()
	tx, err := a.DB.Begin(ctx)
	if err != nil {
		_ = os.Remove(storagePath)
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(ctx)
	var lockedCaseOwner uuid.UUID
	err = tx.QueryRow(ctx, `SELECT c.owner_id FROM cases c JOIN users case_owner ON case_owner.id=c.owner_id AND case_owner.status='active'
		WHERE c.id=$1 AND c.deleted_at IS NULL AND (c.owner_id=$2 OR EXISTS (
			SELECT 1 FROM case_collaborations cc JOIN users collaborator ON collaborator.id=cc.user_id AND collaborator.status='active'
			WHERE cc.case_id=c.id AND cc.user_id=$2 AND cc.revoked_at IS NULL
		)) FOR KEY SHARE OF c`, caseID, user.ID).Scan(&lockedCaseOwner)
	if err == pgx.ErrNoRows {
		_ = os.Remove(storagePath)
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "case not found")
		return
	}
	if err != nil {
		_ = os.Remove(storagePath)
		writeServerError(w, r, err)
		return
	}
	caseOwner := lockedCaseOwner == user.ID
	var lockedTemplateID uuid.UUID
	err = tx.QueryRow(ctx, `SELECT id FROM templates WHERE id=$1 AND ((owner_id IS NULL AND visibility='shared') OR (owner_id=$2 AND visibility='private')) FOR KEY SHARE`, templateID, user.ID).Scan(&lockedTemplateID)
	if err == pgx.ErrNoRows {
		_ = os.Remove(storagePath)
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "template not found")
		return
	}
	if err != nil {
		_ = os.Remove(storagePath)
		writeServerError(w, r, err)
		return
	}
	var documentID, versionID uuid.UUID
	var uploadedAt time.Time
	visibility := "private"
	if !caseOwner {
		visibility = "shared"
	}
	err = tx.QueryRow(ctx, `INSERT INTO documents(case_id,owner_id,title,visibility,download_allowed) VALUES($1,$2,$3,$4,false) RETURNING id`, caseID, user.ID, input.Title, visibility).Scan(&documentID)
	if err == nil {
		err = tx.QueryRow(ctx, `INSERT INTO document_versions(document_id,version_number,storage_key,original_filename,content_type,byte_size,sha256,uploaded_by,scan_status)
			VALUES($1,1,$2,$3,$4,$5,$6,$7,'pending') RETURNING id,created_at`, documentID, filepath.ToSlash(filepath.Join(contentID.String()[:2], contentID.String())), safeFilename(input.Title+".docx"), templateDOCXMIME, len(data), fmt.Sprintf("%x", hash[:]), user.ID).Scan(&versionID, &uploadedAt)
	}
	var scanJobID, queueJobID uuid.UUID
	if err == nil {
		err = tx.QueryRow(ctx, `INSERT INTO file_scans(document_version_id,status) VALUES($1,'queued') RETURNING id`, versionID).Scan(&scanJobID)
	}
	if err == nil {
		err = tx.QueryRow(ctx, `INSERT INTO jobs(kind,owner_id,payload) VALUES('file_scan',$1,$2) RETURNING id`, user.ID, mustJSON(map[string]any{"versionId": versionID, "scanId": scanJobID})).Scan(&queueJobID)
	}
	if err != nil {
		_ = os.Remove(storagePath)
		writeServerError(w, r, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		_ = os.Remove(storagePath)
		writeServerError(w, r, err)
		return
	}
	a.audit(ctx, &user.ID, "create", "document", &documentID, map[string]any{"case_id": caseID, "template_id": templateID, "version_id": versionID, "visibility": visibility})
	writeJSON(w, http.StatusCreated, map[string]any{"id": documentID, "versionId": versionID, "size": len(data), "uploadedAt": uploadedAt.UTC(), "sha256": fmt.Sprintf("%x", hash[:]), "scanStatus": "pending", "scanJobId": queueJobID})
}

func (a *API) getDocument(w http.ResponseWriter, r *http.Request) {
	documentID, err := uuid.Parse(chi.URLParam(r, "documentID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid document id")
		return
	}
	caseID, err := a.documentCaseID(r, documentID)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "document not found")
		return
	}
	if !a.caseAccessOrNotFound(w, r, caseID) {
		return
	}
	var ownerID uuid.UUID
	var folderID *uuid.UUID
	var title, visibility string
	var downloadAllowed bool
	var createdAt, updatedAt time.Time
	var latestUploadedAt *time.Time
	user, _ := currentUser(r.Context())
	err = a.DB.QueryRow(r.Context(), `
		SELECT d.owner_id,d.folder_id,d.title,d.visibility,d.download_allowed,d.created_at,d.updated_at,
		       (SELECT v.created_at FROM document_versions v WHERE v.document_id=d.id ORDER BY v.version_number DESC LIMIT 1)
		FROM documents d WHERE d.id=$1 AND d.deleted_at IS NULL AND (d.owner_id=$2 OR d.visibility='shared')`, documentID, user.ID).
		Scan(&ownerID, &folderID, &title, &visibility, &downloadAllowed, &createdAt, &updatedAt, &latestUploadedAt)
	if err == pgx.ErrNoRows {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "document not found")
		return
	}
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if latestUploadedAt != nil {
		*latestUploadedAt = latestUploadedAt.UTC()
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": documentID, "caseId": caseID, "ownerId": ownerID, "folderId": folderID, "title": title, "visibility": visibility, "downloadAllowed": downloadAllowed, "createdAt": createdAt, "updatedAt": updatedAt, "uploadedAt": createdAt.UTC(), "latestUploadedAt": latestUploadedAt})
}

func (a *API) updateDocument(w http.ResponseWriter, r *http.Request) {
	documentID, err := uuid.Parse(chi.URLParam(r, "documentID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid document id")
		return
	}
	caseID, err := a.documentCaseID(r, documentID)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "document not found")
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
	var input struct {
		Title           *string `json:"title"`
		Visibility      *string `json:"visibility"`
		DownloadAllowed *bool   `json:"downloadAllowed"`
	}
	if err := decodeJSON(r, &input); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "invalid document body")
		return
	}
	if !owner && (input.Title == nil || input.Visibility != nil || input.DownloadAllowed != nil) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "document not found")
		return
	}
	if input.Visibility != nil && *input.Visibility != "private" && *input.Visibility != "shared" {
		writeError(w, r, http.StatusBadRequest, "INVALID_VISIBILITY", "visibility must be private or shared")
		return
	}
	if input.Title != nil && strings.TrimSpace(*input.Title) == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "title cannot be empty")
		return
	}
	var title any
	if input.Title != nil {
		title = strings.TrimSpace(*input.Title)
	}
	result, err := a.DB.Exec(r.Context(), `UPDATE documents SET title=COALESCE($1,title),visibility=COALESCE($2,visibility),download_allowed=COALESCE($3,download_allowed),updated_at=now() WHERE id=$4 AND owner_id=$5 AND deleted_at IS NULL`, title, input.Visibility, input.DownloadAllowed, documentID, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if result.RowsAffected() == 0 {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "document not found")
		return
	}
	a.audit(r.Context(), &user.ID, "update", "document", &documentID, nil)
	a.getDocument(w, r)
}

func (a *API) deleteDocument(w http.ResponseWriter, r *http.Request) {
	documentID, err := uuid.Parse(chi.URLParam(r, "documentID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid document id")
		return
	}
	user, _ := currentUser(r.Context())
	result, err := a.DB.Exec(r.Context(), `UPDATE documents d SET deleted_at=now(),updated_at=now()
		WHERE d.id=$1 AND d.deleted_at IS NULL
		AND EXISTS (
			SELECT 1 FROM cases c
			WHERE c.id=d.case_id AND c.deleted_at IS NULL
			AND ((c.owner_id=$2 AND EXISTS (SELECT 1 FROM users u WHERE u.id=$2 AND u.status='active')) OR EXISTS (
				SELECT 1 FROM case_collaborations cc JOIN users u ON u.id=cc.user_id AND u.status='active'
				WHERE cc.case_id=c.id AND cc.user_id=$2 AND cc.revoked_at IS NULL
			))
			AND (c.owner_id=$2 OR d.owner_id=$2)
		)`, documentID, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if result.RowsAffected() == 0 {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "document not found")
		return
	}
	a.audit(r.Context(), &user.ID, "delete", "document", &documentID, nil)
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) uploadDocumentVersion(w http.ResponseWriter, r *http.Request) {
	documentID, err := uuid.Parse(chi.URLParam(r, "documentID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid document id")
		return
	}
	caseID, err := a.documentCaseID(r, documentID)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "document not found")
		return
	}
	if !a.caseAccessOrNotFound(w, r, caseID) {
		return
	}
	user, _ := currentUser(r.Context())
	var ownerID uuid.UUID
	if err := a.DB.QueryRow(r.Context(), `SELECT owner_id FROM documents WHERE id=$1 AND deleted_at IS NULL`, documentID).Scan(&ownerID); err != nil {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "document not found")
		return
	}
	if ownerID != user.ID {
		writeError(w, r, http.StatusForbidden, "ACTION_FORBIDDEN", "only the document owner can upload a new version")
		return
	}
	if err := r.ParseMultipartForm(a.Config.MaxUploadBytes); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_MULTIPART", "multipart form is invalid")
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "FILE_REQUIRED", "file is required")
		return
	}
	defer file.Close()
	contentID := uuid.New()
	storagePath := pathForStorage(a.Config.FileStorageDir, contentID)
	if err := ensureStoragePath(storagePath); err != nil {
		writeServerError(w, r, err)
		return
	}
	destination, err := os.OpenFile(storagePath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o640)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	hash := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(destination, hash), io.LimitReader(file, a.Config.MaxUploadBytes+1))
	closeErr := destination.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(storagePath)
		if copyErr != nil {
			writeServerError(w, r, copyErr)
		} else {
			writeServerError(w, r, closeErr)
		}
		return
	}
	if written > a.Config.MaxUploadBytes {
		_ = os.Remove(storagePath)
		writeError(w, r, http.StatusRequestEntityTooLarge, "FILE_TOO_LARGE", "file exceeds upload limit")
		return
	}
	tx, err := a.DB.Begin(r.Context())
	if err != nil {
		_ = os.Remove(storagePath)
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	var lockedDocumentID uuid.UUID
	if err := tx.QueryRow(r.Context(), `SELECT id FROM documents WHERE id=$1 AND deleted_at IS NULL FOR UPDATE`, documentID).Scan(&lockedDocumentID); err != nil {
		if err == pgx.ErrNoRows {
			_ = os.Remove(storagePath)
			writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "document not found")
			return
		}
		_ = os.Remove(storagePath)
		writeServerError(w, r, err)
		return
	}
	var versionID uuid.UUID
	var uploadedAt time.Time
	err = tx.QueryRow(r.Context(), `INSERT INTO document_versions(document_id,version_number,storage_key,original_filename,content_type,byte_size,sha256,uploaded_by,scan_status) SELECT $1,COALESCE(MAX(version_number),0)+1,$2,$3,$4,$5,$6,$7,'pending' FROM document_versions WHERE document_id=$1 RETURNING id,created_at`, documentID, filepath.ToSlash(filepath.Join(contentID.String()[:2], contentID.String())), safeFilename(header.Filename), header.Header.Get("Content-Type"), written, hex.EncodeToString(hash.Sum(nil)), user.ID).Scan(&versionID, &uploadedAt)
	if err != nil {
		_ = os.Remove(storagePath)
		writeServerError(w, r, err)
		return
	}
	var scanJobID uuid.UUID
	if err = tx.QueryRow(r.Context(), `INSERT INTO file_scans(document_version_id,status) VALUES($1,'queued') RETURNING id`, versionID).Scan(&scanJobID); err != nil {
		_ = os.Remove(storagePath)
		writeServerError(w, r, err)
		return
	}
	var queueJobID uuid.UUID
	if err = tx.QueryRow(r.Context(), `INSERT INTO jobs(kind,owner_id,payload) VALUES('file_scan',$1,$2) RETURNING id`, user.ID, mustJSON(map[string]any{"versionId": versionID, "scanId": scanJobID})).Scan(&queueJobID); err != nil {
		_ = os.Remove(storagePath)
		writeServerError(w, r, err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		_ = os.Remove(storagePath)
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "create", "document_version", &versionID, map[string]any{"document_id": documentID, "case_id": caseID})
	writeJSON(w, http.StatusCreated, map[string]any{"documentId": documentID, "versionId": versionID, "size": written, "uploadedAt": uploadedAt.UTC(), "sha256": hex.EncodeToString(hash.Sum(nil)), "scanStatus": "pending", "scanJobId": queueJobID})
}

func (a *API) downloadDocument(w http.ResponseWriter, r *http.Request) {
	documentID, err := uuid.Parse(chi.URLParam(r, "documentID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid document id")
		return
	}
	caseID, err := a.documentCaseID(r, documentID)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "document not found")
		return
	}
	if !a.caseAccessOrNotFound(w, r, caseID) {
		return
	}
	user, _ := currentUser(r.Context())
	var storageKey, filename, contentType string
	var ownerID uuid.UUID
	var visibility, scanStatus string
	var downloadAllowed, collaboratorCanDownload bool
	err = a.DB.QueryRow(r.Context(), `SELECT d.owner_id,d.visibility,d.download_allowed,coalesce(cc.can_download_documents,false),v.storage_key,v.original_filename,v.content_type,v.scan_status FROM documents d LEFT JOIN case_collaborations cc ON cc.case_id=d.case_id AND cc.user_id=$2 AND cc.revoked_at IS NULL JOIN LATERAL (SELECT * FROM document_versions WHERE document_id=d.id ORDER BY version_number DESC LIMIT 1) v ON true WHERE d.id=$1 AND d.deleted_at IS NULL`, documentID, user.ID).Scan(&ownerID, &visibility, &downloadAllowed, &collaboratorCanDownload, &storageKey, &filename, &contentType, &scanStatus)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "document not found")
		return
	}
	caseOwner, ownerErr := a.isCaseOwner(r.Context(), user.ID, caseID)
	if ownerErr != nil {
		writeServerError(w, r, ownerErr)
		return
	}
	canDownload := ownerID == user.ID || (visibility == "shared" && (caseOwner || (downloadAllowed && collaboratorCanDownload)))
	if scanStatus != "passed" || !canDownload {
		writeError(w, r, http.StatusForbidden, "ACTION_FORBIDDEN", "document download is not allowed")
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
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename*=UTF-8''%s", urlPathEscape(filename)))
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, filename, time.Time{}, file)
}

func (a *API) canUseDocument(ctx context.Context, userID, caseID, ownerID uuid.UUID, visibility string, downloadAllowed bool) (bool, error) {
	if ownerID == userID {
		return true, nil
	}
	if visibility != "shared" {
		return false, nil
	}
	var allowed bool
	err := a.DB.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM cases WHERE id=$1 AND owner_id=$2 AND deleted_at IS NULL
		UNION ALL
		SELECT 1 FROM case_collaborations WHERE case_id=$1 AND user_id=$2 AND revoked_at IS NULL AND $3::boolean = true AND can_download_documents=true
	)`, caseID, userID, downloadAllowed).Scan(&allowed)
	return allowed, err
}

func (a *API) documentCaseID(r *http.Request, documentID uuid.UUID) (uuid.UUID, error) {
	var caseID uuid.UUID
	err := a.DB.QueryRow(r.Context(), `SELECT case_id FROM documents WHERE id=$1 AND deleted_at IS NULL`, documentID).Scan(&caseID)
	return caseID, err
}

func urlPathEscape(value string) string {
	return url.PathEscape(value)
}

func safeFilename(value string) string {
	value = filepath.Base(strings.TrimSpace(value))
	value = strings.Map(func(character rune) rune {
		if character == '\r' || character == '\n' || character < 0x20 || character == 0x7f {
			return -1
		}
		return character
	}, value)
	value = strings.NewReplacer(`"`, "_", "'", "_", `\`, "_").Replace(value)
	if value == "" || value == "." || value == ".." || value == string(filepath.Separator) {
		return "document"
	}
	return value
}
