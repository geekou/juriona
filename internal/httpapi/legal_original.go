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
	IndexStatus  string     `json:"indexStatus,omitempty"`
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
}

func legalOriginalStatus(ctx context.Context, q rowQuerier, lawID uuid.UUID) (legalOriginal, error) {
	var original legalOriginal
	var key string
	err := q.QueryRow(ctx, `
		SELECT CASE WHEN o.document_id IS NOT NULL THEN 'ready'
		            WHEN d.flk_version_id IS NULL THEN 'unavailable'
		            ELSE coalesce(j.status,'not_downloaded') END,
		       j.id,o.downloaded_at,coalesce(o.byte_size,0),coalesce(o.storage_key,''),
		       CASE WHEN o.index_status<>'indexed' AND j.status IN ('queued','running','failed') THEN j.status
		            ELSE coalesce(o.index_status,'') END
		FROM legal_documents d LEFT JOIN legal_originals o ON o.document_id=d.id
		LEFT JOIN LATERAL (SELECT id,status FROM jobs WHERE kind='legal_original' AND payload->>'lawId'=d.id::text
		                  ORDER BY (status IN ('queued','running')) DESC,created_at DESC,id DESC LIMIT 1) j ON true WHERE d.id=$1`, lawID).
		Scan(&original.Status, &original.JobID, &original.DownloadedAt, &original.ByteSize, &key, &original.IndexStatus)
	if original.Status == "ready" {
		original.setReady(lawID, key)
		if original.IndexStatus != "queued" && original.IndexStatus != "running" {
			original.JobID = nil
		}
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
	original, err := a.prepareLegalOriginal(ctx, user.ID, lawID, true)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "legal document not found")
	case err != nil:
		writeServerError(w, r, err)
	case original.Status == "unavailable":
		writeError(w, r, http.StatusConflict, "LEGAL_ORIGINAL_UNAVAILABLE", "no official original is linked to this version")
	case original.Status == "ready":
		writeJSON(w, http.StatusOK, original)
	case !a.Config.FLKEnabled && original.Status != "queued" && original.Status != "running":
		writeError(w, r, http.StatusServiceUnavailable, "FLK_DISABLED", "FLK access is disabled")
	default:
		writeJSON(w, http.StatusAccepted, original)
	}
}

func (a *API) prepareLegalOriginal(ctx context.Context, userID, lawID uuid.UUID, retry bool) (legalOriginal, error) {
	tx, err := a.DB.Begin(ctx)
	if err != nil {
		return legalOriginal{}, err
	}
	defer tx.Rollback(ctx)
	var versionID *string
	if err := tx.QueryRow(ctx, `SELECT flk_version_id FROM legal_documents WHERE id=$1 FOR NO KEY UPDATE`, lawID).Scan(&versionID); err != nil {
		return legalOriginal{}, err
	}
	original, err := legalOriginalStatus(ctx, tx, lawID)
	if err != nil || versionID == nil {
		return original, err
	}
	cached := original.Status == "ready"
	if cached {
		if original.IndexStatus != "pending" && !(retry && original.IndexStatus == "failed") {
			return original, nil
		}
	} else if !a.Config.FLKEnabled || (original.Status != "not_downloaded" && !(retry && original.Status == "failed")) {
		return original, nil
	}
	var jobID uuid.UUID
	if err := tx.QueryRow(ctx, `INSERT INTO jobs(kind,owner_id,payload) VALUES('legal_original',$1,$2) RETURNING id`,
		userID, mustJSON(map[string]any{"lawId": lawID})).Scan(&jobID); err != nil {
		return original, err
	}
	if err := tx.Commit(ctx); err != nil {
		return original, err
	}
	original.JobID = &jobID
	if cached {
		original.IndexStatus = "queued"
	} else {
		original.Status = "queued"
	}
	return original, nil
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
	case ".wps":
		contentType, filename = "application/x-kingsoft-wps", "law.wps"
	case ".doc":
		contentType, filename = "application/msword", "law.doc"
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
	var input struct {
		LawID uuid.UUID `json:"lawId"`
	}
	if err := json.Unmarshal(payload, &input); err != nil {
		return err
	}
	var versionID, cachedKey, indexStatus string
	if err := a.DB.QueryRow(ctx, `SELECT d.flk_version_id,coalesce(o.storage_key,''),coalesce(o.index_status,'')
		FROM legal_documents d LEFT JOIN legal_originals o ON o.document_id=d.id
		WHERE d.id=$1 AND d.flk_version_id IS NOT NULL`, input.LawID).Scan(&versionID, &cachedKey, &indexStatus); err != nil {
		return err
	}
	if indexStatus == "indexed" {
		return nil
	}
	if cachedKey != "" {
		path, err := safeExistingStoragePath(a.Config.FileStorageDir, cachedKey)
		if err != nil {
			return fmt.Errorf("cached official original is not accessible")
		}
		return a.saveLegalOriginalIndex(ctx, jobID, leaseToken, input.LawID, nil, cachedKey, path, 0, nil)
	}
	if !a.Config.FLKEnabled {
		return fmt.Errorf("FLK access is disabled")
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
			PDF     string `json:"ossPdfPath"`
			Word    string `json:"ossWordPath"`
			WPS     string `json:"ossWpsPath"`
			WordOFD string `json:"ossWordOfdPath"`
		} `json:"ossFile"`
	}
	if err := json.Unmarshal(result.Data, &details); err != nil || details.ID != versionID {
		return fmt.Errorf("invalid details for this FLK version")
	}
	if err := details.normalize(); err != nil {
		return err
	}
	var format, requestedFormat string
	wordPath := strings.TrimSpace(details.Files.Word)
	switch {
	case wordPath != "" && strings.EqualFold(filepath.Ext(wordPath), ".docx"):
		format, requestedFormat = "docx", "docx"
	case wordPath != "" || strings.TrimSpace(details.Files.WPS) != "" || strings.TrimSpace(details.Files.WordOFD) != "":
		format, requestedFormat = "wps", "wps"
	case strings.TrimSpace(details.Files.PDF) != "":
		format, requestedFormat = "pdf", "pdf"
	default:
		return fmt.Errorf("no official Word or PDF file found for this FLK version")
	}
	query := url.Values{"bbbs": {versionID}, "format": {requestedFormat}, "fileId": {""}}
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
	if parsed, err := url.Parse(download.URL); err == nil && requestedFormat == "wps" {
		switch ext := strings.ToLower(filepath.Ext(parsed.Path)); ext {
		case ".docx", ".doc", ".wps":
			format = ext[1:]
		}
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
	return a.saveLegalOriginalIndex(ctx, jobID, leaseToken, input.LawID, &details.flkMetadata, key, path, size, &saved)
}

func (a *API) saveLegalOriginalIndex(ctx context.Context, jobID, leaseToken, lawID uuid.UUID, metadata *flkMetadata, key, path string, size int64, saved *bool) error {
	format := strings.TrimPrefix(filepath.Ext(key), ".")
	text, extractErr := extractLegalText(ctx, path, format)
	indexStatus := "indexed"
	if extractErr != nil || text == "" {
		indexStatus = "failed"
		text = ""
		a.Logger.Warn("could not index official original", "law_id", lawID, "format", format, "error", extractErr)
	}
	articles := splitLegalArticles(text)
	tx, err := a.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var locked uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT id FROM jobs WHERE id=$1 AND lease_token=$2 AND status='running' FOR UPDATE`, jobID, leaseToken).Scan(&locked); err != nil {
		return err
	}
	if metadata != nil {
		if err := upsertFLKDocument(ctx, tx, *metadata); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO legal_originals(document_id,storage_key,byte_size,index_status,body_text) VALUES($1,$2,$3,$4,$5)`,
			lawID, key, size, indexStatus, nullableString(text)); err != nil {
			return err
		}
	} else if _, err := tx.Exec(ctx, `UPDATE legal_originals SET index_status=$2,body_text=$3 WHERE document_id=$1`, lawID, indexStatus, nullableString(text)); err != nil {
		return err
	}
	if err := indexLegalArticles(ctx, tx, lawID, articles); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE jobs SET status='completed',completed_at=now(),lease_token=NULL,locked_at=NULL WHERE id=$1`, jobID); err != nil {
		return err
	}
	// Keep a successfully written file if the commit outcome is uncertain.
	if saved != nil {
		*saved = true
	}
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
	prefix, _ := reader.Peek(8)
	const zipSignature = "PK\x03\x04"
	const compoundSignature = "\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1"
	isZIP := strings.HasPrefix(string(prefix), zipSignature)
	if !(format == "pdf" && strings.HasPrefix(string(prefix), "%PDF-")) &&
		!(format == "docx" && isZIP) &&
		!(format == "doc" && string(prefix) == compoundSignature) &&
		!(format == "wps" && (string(prefix) == compoundSignature || isZIP)) {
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
	if isZIP && !hasDOCXParts(path) {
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
