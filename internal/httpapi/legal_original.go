package httpapi

import (
	"archive/zip"
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const legalDOCXMIME = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"

type legalOriginal struct {
	Status       string     `json:"status"`
	Format       string     `json:"format,omitempty"`
	JobID        *uuid.UUID `json:"jobId,omitempty"`
	PreviewURL   string     `json:"previewUrl,omitempty"`
	DownloadedAt *time.Time `json:"downloadedAt,omitempty"`
	ByteSize     int64      `json:"byteSize,omitempty"`
}

func (original *legalOriginal) setReady(lawID uuid.UUID, storageKey string) {
	original.Status = "ready"
	// Storage keys already encode the format, including pre-existing PDFs.
	original.Format = strings.TrimPrefix(filepath.Ext(storageKey), ".")
	original.PreviewURL = "/api/v1/laws/" + lawID.String() + "/content"
	original.JobID = nil
}

func (a *API) legalOriginalStatus(ctx context.Context, lawID uuid.UUID) (legalOriginal, error) {
	var original legalOriginal
	var key string
	err := a.DB.QueryRow(ctx, `
		SELECT CASE WHEN o.document_id IS NOT NULL THEN 'ready'
		            WHEN d.flk_version_id IS NULL THEN 'unavailable'
		            ELSE coalesce(j.status,'not_downloaded') END,
		       j.id,o.downloaded_at,coalesce(o.byte_size,0),coalesce(o.storage_key,'')
		FROM legal_documents d LEFT JOIN legal_originals o ON o.document_id=d.id
		LEFT JOIN LATERAL (SELECT id,status FROM jobs WHERE kind='legal_original' AND payload->>'lawId'=d.id::text
		                  ORDER BY (status IN ('queued','running')) DESC,created_at DESC,id DESC LIMIT 1) j ON true WHERE d.id=$1`, lawID).
		Scan(&original.Status, &original.JobID, &original.DownloadedAt, &original.ByteSize, &key)
	if original.Status == "ready" {
		original.setReady(lawID, key)
	}
	return original, err
}

func (a *API) requestLegalOriginal(w http.ResponseWriter, r *http.Request) {
	lawID, err := parseUUIDParam(r, "lawID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid law id")
		return
	}
	ctx := r.Context()
	user, _ := currentUser(ctx)
	tx, err := a.DB.Begin(ctx)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(ctx)
	var versionID *string
	err = tx.QueryRow(ctx, `SELECT flk_version_id FROM legal_documents WHERE id=$1 FOR NO KEY UPDATE`, lawID).Scan(&versionID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "legal document not found")
		return
	}
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	var original legalOriginal
	var key string
	err = tx.QueryRow(ctx, `SELECT downloaded_at,byte_size,storage_key FROM legal_originals WHERE document_id=$1`, lawID).
		Scan(&original.DownloadedAt, &original.ByteSize, &key)
	if err == nil {
		original.setReady(lawID, key)
		writeJSON(w, http.StatusOK, original)
		return
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		writeServerError(w, r, err)
		return
	}
	if versionID == nil {
		writeError(w, r, http.StatusConflict, "LEGAL_ORIGINAL_UNAVAILABLE", "no official original is linked to this version")
		return
	}
	if !a.Config.FLKEnabled {
		writeError(w, r, http.StatusServiceUnavailable, "FLK_DISABLED", "FLK access is disabled")
		return
	}
	var jobID uuid.UUID
	err = tx.QueryRow(ctx, `SELECT id,status FROM jobs WHERE kind='legal_original' AND payload->>'lawId'=$1 AND status IN ('queued','running')`, lawID.String()).Scan(&jobID, &original.Status)
	if errors.Is(err, pgx.ErrNoRows) {
		original.Status = "queued"
		err = tx.QueryRow(ctx, `INSERT INTO jobs(kind,owner_id,payload) VALUES('legal_original',$1,$2) RETURNING id`,
			user.ID, mustJSON(map[string]any{"lawId": lawID})).Scan(&jobID)
	}
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeServerError(w, r, err)
		return
	}
	original.JobID = &jobID
	writeJSON(w, http.StatusAccepted, original)
}

func (a *API) previewLegalOriginal(w http.ResponseWriter, r *http.Request) {
	lawID, err := parseUUIDParam(r, "lawID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid law id")
		return
	}
	var storageKey string
	err = a.DB.QueryRow(r.Context(), `SELECT storage_key FROM legal_originals WHERE document_id=$1`, lawID).Scan(&storageKey)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, r, http.StatusNotFound, "LEGAL_ORIGINAL_UNAVAILABLE", "official file is not available")
		return
	}
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	var contentType, filename string
	switch filepath.Ext(storageKey) {
	case ".pdf":
		contentType, filename = "application/pdf", "law.pdf"
	case ".docx":
		contentType, filename = legalDOCXMIME, "law.docx"
	default:
		writeError(w, r, http.StatusNotFound, "LEGAL_ORIGINAL_UNAVAILABLE", "official file format is not supported")
		return
	}
	path, err := safeExistingStoragePath(a.Config.FileStorageDir, storageKey)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "LEGAL_ORIGINAL_UNAVAILABLE", "official file is not available")
		return
	}
	file, err := os.Open(path)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "LEGAL_ORIGINAL_UNAVAILABLE", "official file is not available")
		return
	}
	defer file.Close()
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`inline; filename=%q`, filename))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Access-Control-Expose-Headers", "Accept-Ranges, Content-Range, Content-Disposition")
	http.ServeContent(w, r, filename, time.Time{}, file)
}

func (a *API) runLegalOriginalJob(ctx context.Context, jobID, leaseToken uuid.UUID, payload []byte) error {
	if !a.Config.FLKEnabled {
		return fmt.Errorf("FLK access is disabled")
	}
	var input struct {
		LawID uuid.UUID `json:"lawId"`
	}
	if err := json.Unmarshal(payload, &input); err != nil {
		return err
	}
	var versionID string
	var cached bool
	if err := a.DB.QueryRow(ctx, `SELECT flk_version_id,EXISTS(SELECT 1 FROM legal_originals WHERE document_id=$1)
		FROM legal_documents WHERE id=$1 AND flk_version_id IS NOT NULL`, input.LawID).Scan(&versionID, &cached); err != nil {
		return err
	}
	if cached {
		return nil
	}
	if !flkVersionID.MatchString(versionID) {
		return fmt.Errorf("invalid FLK version ID")
	}
	client := a.flkClient()
	defer client.CloseIdleConnections()
	result, err := readFLK(ctx, client, http.MethodGet, "/law-search/search/flfgDetails?bbbs="+url.QueryEscape(versionID), nil)
	if err != nil {
		return err
	}
	var details struct {
		flkMetadata
		Files struct {
			PDF  string `json:"ossPdfPath"`
			Word string `json:"ossWordPath"`
		} `json:"ossFile"`
	}
	if err := json.Unmarshal(result.Data, &details); err != nil || details.ID != versionID {
		return fmt.Errorf("invalid details for this FLK version")
	}
	if err := details.normalize(); err != nil {
		return err
	}
	var format string
	switch {
	case strings.TrimSpace(details.Files.PDF) != "":
		format = "pdf"
	case strings.TrimSpace(details.Files.Word) != "":
		format = "docx"
	default:
		return fmt.Errorf("no official PDF or DOCX found for this FLK version")
	}
	query := url.Values{"bbbs": {versionID}, "format": {format}, "fileId": {""}}
	result, err = readFLK(ctx, client, http.MethodGet, "/law-search/download/pc?"+query.Encode(), nil)
	if err != nil {
		return err
	}
	var download struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(result.Data, &download); err != nil {
		return fmt.Errorf("invalid FLK original link response")
	}
	key := filepath.ToSlash(filepath.Join("legal-originals", uuid.NewString()+"."+format))
	path, err := safeStoragePath(a.Config.FileStorageDir, key)
	if err != nil {
		return err
	}
	size, err := downloadFLKOriginal(ctx, client, download.URL, path, format)
	if err != nil {
		return err
	}
	saved := false
	defer func() {
		if !saved {
			_ = os.Remove(path)
		}
	}()
	tx, err := a.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var locked uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT id FROM jobs WHERE id=$1 AND lease_token=$2 AND status='running' FOR UPDATE`, jobID, leaseToken).Scan(&locked); err != nil {
		return err
	}
	if err := upsertFLKDocument(ctx, tx, details.flkMetadata); err != nil {
		return err
	}
	inserted, err := tx.Exec(ctx, `INSERT INTO legal_originals(document_id,storage_key,byte_size) VALUES($1,$2,$3) ON CONFLICT DO NOTHING`, input.LawID, key, size)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE jobs SET status='completed',completed_at=now(),lease_token=NULL,locked_at=NULL WHERE id=$1`, jobID); err != nil {
		return err
	}
	// Keep a successfully written file if the commit outcome is uncertain.
	saved = inserted.RowsAffected() == 1
	return tx.Commit(ctx)
}

func downloadFLKOriginal(ctx context.Context, client *http.Client, sourceURL, path, format string) (int64, error) {
	parsed, err := url.Parse(sourceURL)
	if err != nil || parsed.Scheme != "https" || parsed.Host != flkFileHost || parsed.User != nil {
		return 0, fmt.Errorf("unrecognized FLK original file host")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sourceURL, nil)
	if err != nil {
		return 0, fmt.Errorf("invalid FLK original file URL")
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("could not download FLK original file")
	}
	defer res.Body.Close()
	const maxBytes = 64 << 20
	if res.StatusCode != http.StatusOK || res.ContentLength > maxBytes {
		return 0, fmt.Errorf("FLK original file unavailable or larger than 64 MiB")
	}
	reader := bufio.NewReader(io.LimitReader(res.Body, maxBytes+1))
	magic := "%PDF-"
	if format == "docx" {
		magic = "PK\x03\x04"
	}
	if prefix, err := reader.Peek(len(magic)); err != nil || string(prefix) != magic {
		return 0, fmt.Errorf("FLK did not return the expected %s file", format)
	}
	if err := ensureStoragePath(path); err != nil {
		return 0, err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return 0, err
	}
	size, copyErr := io.Copy(file, reader)
	closeErr := file.Close()
	if copyErr != nil || closeErr != nil || size > maxBytes || (res.ContentLength >= 0 && size != res.ContentLength) {
		_ = os.Remove(path)
		return 0, fmt.Errorf("FLK original download was incomplete or exceeded 64 MiB")
	}
	if format == "docx" && !hasDOCXParts(path) {
		_ = os.Remove(path)
		return 0, fmt.Errorf("FLK did not return a DOCX document")
	}
	return size, nil
}

func hasDOCXParts(path string) bool {
	archive, err := zip.OpenReader(path)
	if err != nil {
		return false
	}
	defer archive.Close()
	var contentTypes, document bool
	for _, part := range archive.File {
		if part.UncompressedSize64 == 0 {
			continue
		}
		switch part.Name {
		case "[Content_Types].xml":
			contentTypes = true
		case "word/document.xml":
			document = true
		}
	}
	return contentTypes && document
}
