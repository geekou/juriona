package httpapi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"path"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

const (
	aiAttachmentMax = 8 << 20
	aiAttachmentTTL = time.Hour
	attachmentModel = "deepseek-flash"
)

var errAttachmentUnavailable = errors.New("temporary attachment is unavailable or expired")

type aiAttachment struct {
	ID        uuid.UUID `json:"id"`
	Filename  string    `json:"filename"`
	ByteSize  int64     `json:"byteSize"`
	ExpiresAt time.Time `json:"expiresAt"`
	fileID    string
}

func temporaryFilePurpose(name string, data []byte) string {
	ext := strings.ToLower(path.Ext(name))
	detected := http.DetectContentType(data)
	switch ext {
	case ".jpg", ".jpeg", ".png", ".gif", ".webp":
		expected := map[string]string{".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png", ".gif": "image/gif", ".webp": "image/webp"}
		if detected == expected[ext] {
			return "user_data"
		}
	case ".pdf":
		if bytes.HasPrefix(data, []byte("%PDF-")) {
			return "text_recognition"
		}
	case ".docx", ".pptx", ".xlsx":
		if bytes.HasPrefix(data, []byte("PK\x03\x04")) {
			if ext == ".xlsx" {
				return "user_data"
			}
			return "text_recognition"
		}
	case ".txt", ".md", ".csv", ".json":
		if utf8.Valid(data) && !bytes.ContainsRune(data, 0) {
			return "user_data"
		}
	}
	return ""
}

func (a *API) uploadAITemporaryAttachment(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	r.Body = http.MaxBytesReader(w, r.Body, aiAttachmentMax+(64<<10))
	if err := r.ParseMultipartForm(aiAttachmentMax + (64 << 10)); err != nil {
		var size *http.MaxBytesError
		if errors.As(err, &size) {
			writeError(w, r, 413, "AI_ATTACHMENT_TOO_LARGE", "attachment exceeds 8 MiB")
		} else {
			writeError(w, r, 400, "INVALID_REQUEST", "expected multipart form data")
		}
		return
	}
	defer r.MultipartForm.RemoveAll()
	confirmation := r.MultipartForm.Value["confirmed"]
	if len(confirmation) != 1 || confirmation[0] != "true" {
		writeError(w, r, 400, "EXTERNAL_CONFIRMATION_REQUIRED", "confirm this file can be sent to DeepSeek")
		return
	}
	if len(r.MultipartForm.File) != 1 || len(r.MultipartForm.File["file"]) != 1 {
		writeError(w, r, 400, "INVALID_REQUEST", "exactly one file is required")
		return
	}
	header := r.MultipartForm.File["file"][0]
	file, err := header.Open()
	if err != nil {
		writeError(w, r, 400, "INVALID_REQUEST", "could not read the attachment")
		return
	}
	defer file.Close()
	name := path.Base(strings.ReplaceAll(header.Filename, "\\", "/"))
	data, err := io.ReadAll(io.LimitReader(file, aiAttachmentMax+1))
	if err != nil || len(data) == 0 || utf8.RuneCountInString(name) > 180 || strings.ContainsFunc(name, unicode.IsControl) {
		writeError(w, r, 400, "INVALID_REQUEST", "invalid attachment")
		return
	}
	if len(data) > aiAttachmentMax {
		writeError(w, r, 413, "AI_ATTACHMENT_TOO_LARGE", "attachment exceeds 8 MiB")
		return
	}
	purpose := temporaryFilePurpose(name, data)
	if purpose == "" {
		writeError(w, r, 415, "AI_ATTACHMENT_UNSUPPORTED", "unsupported attachment type")
		return
	}
	base, key, err := a.deepSeekCredential(r.Context(), user.ID)
	if err != nil || key == "" || !strings.HasPrefix(base, "https://") || validateAIBaseURL(base, a.Config.Environment) != nil {
		writeError(w, r, 409, "CHAT_PROFILE_REQUIRED", "configure an enabled HTTPS DeepSeek profile")
		return
	}
	started := time.Now().UTC()
	providerID, err := uploadDeepSeekFileWithTTL(r.Context(), a.chatProviderClient(2*time.Minute), base+"/files", key, purpose, name, bytes.NewReader(data), int(aiAttachmentTTL/time.Second))
	if err != nil {
		writeError(w, r, 502, "AI_ATTACHMENT_UPLOAD_FAILED", "DeepSeek could not process the attachment")
		return
	}
	attachment := aiAttachment{Filename: name, ByteSize: int64(len(data)), ExpiresAt: started.Add(aiAttachmentTTL)}
	err = a.DB.QueryRow(r.Context(), `INSERT INTO ai_temporary_attachments(user_id,base_url,provider_file_id,filename,byte_size,expires_at)
		VALUES($1,$2,$3,$4,$5,$6) RETURNING id`, user.ID, base, providerID, name, attachment.ByteSize, attachment.ExpiresAt).Scan(&attachment.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 201, attachment)
}

func (a *API) deleteAITemporaryAttachment(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "attachmentID"))
	if err != nil {
		writeError(w, r, 400, "INVALID_ID", "invalid attachment id")
		return
	}
	user, _ := currentUser(r.Context())
	res, err := a.DB.Exec(r.Context(), `DELETE FROM ai_temporary_attachments WHERE id=$1 AND user_id=$2`, id, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if res.RowsAffected() == 0 {
		writeError(w, r, 404, "RESOURCE_NOT_FOUND", "attachment not found")
		return
	}
	w.WriteHeader(204)
}

func (a *API) resolveAIAttachments(ctx context.Context, user uuid.UUID, base string, ids []uuid.UUID) ([]aiAttachment, error) {
	files := make([]aiAttachment, 0, len(ids))
	if len(ids) == 0 {
		return files, nil
	}
	rows, err := a.DB.Query(ctx, `SELECT f.id,f.filename,f.byte_size,f.expires_at,f.provider_file_id
		FROM unnest($1::uuid[]) WITH ORDINALITY AS picked(id,position)
		JOIN ai_temporary_attachments f ON f.id=picked.id
		WHERE f.user_id=$2 AND f.base_url=$3 AND f.expires_at>now() ORDER BY picked.position`, ids, user, strings.TrimRight(base, "/"))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var total int64
	seen := make(map[uuid.UUID]bool)
	for rows.Next() {
		var f aiAttachment
		if err := rows.Scan(&f.ID, &f.Filename, &f.ByteSize, &f.ExpiresAt, &f.fileID); err != nil {
			return nil, err
		}
		if seen[f.ID] {
			return nil, errAttachmentUnavailable
		}
		seen[f.ID] = true
		total += f.ByteSize
		files = append(files, f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(files) != len(ids) || total > 24<<20 {
		return nil, errAttachmentUnavailable
	}
	return files, nil
}
