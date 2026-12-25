package httpapi

import (
	"bytes"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"

	"github.com/jackc/pgx/v5"
)

const maxAvatarBytes = 2 << 20
const maxAvatarSide = 2048

var errAvatarSize = errors.New("avatar exceeds limits")
var errAvatarFormat = errors.New("invalid avatar image")

// Re-encode pixels only: do not store user-supplied filenames, EXIF, or trailing data.
func normalizeAvatar(data []byte) ([]byte, error) {
	if len(data) > maxAvatarBytes {
		return nil, errAvatarSize
	}
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || (format != "jpeg" && format != "png") || config.Width < 1 || config.Height < 1 {
		return nil, errAvatarFormat
	}
	if config.Width > maxAvatarSide || config.Height > maxAvatarSide {
		return nil, errAvatarSize
	}
	img, decoded, err := image.Decode(bytes.NewReader(data))
	if err != nil || decoded != format || img.Bounds().Dx() != config.Width || img.Bounds().Dy() != config.Height {
		return nil, errAvatarFormat
	}
	var out bytes.Buffer
	if format == "jpeg" {
		err = jpeg.Encode(&out, img, &jpeg.Options{Quality: 90})
	} else {
		err = png.Encode(&out, img)
	}
	if err != nil {
		return nil, errAvatarFormat
	}
	if out.Len() > maxAvatarBytes {
		return nil, errAvatarSize
	}
	return out.Bytes(), nil
}

func (a *API) putAvatar(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxAvatarBytes+(64<<10))
	if err := r.ParseMultipartForm(maxAvatarBytes); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, r, http.StatusRequestEntityTooLarge, "FILE_TOO_LARGE", "avatar upload is too large")
			return
		}
		writeError(w, r, http.StatusBadRequest, "INVALID_MULTIPART", "invalid multipart form")
		return
	}
	defer r.MultipartForm.RemoveAll()
	files := r.MultipartForm.File["file"]
	if len(files) != 1 || len(r.MultipartForm.File) != 1 || len(r.MultipartForm.Value) != 0 {
		writeError(w, r, http.StatusBadRequest, "FILE_REQUIRED", "provide exactly one file")
		return
	}
	file, err := files[0].Open()
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxAvatarBytes+1))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_MULTIPART", "cannot read file")
		return
	}
	avatar, err := normalizeAvatar(data)
	if errors.Is(err, errAvatarSize) {
		writeError(w, r, http.StatusRequestEntityTooLarge, "FILE_TOO_LARGE", "maximum avatar size is 2 MiB and 2048 pixels per side")
		return
	}
	if err != nil {
		writeError(w, r, http.StatusUnsupportedMediaType, "INVALID_AVATAR", "provide a valid JPEG or PNG image")
		return
	}
	a.storeAvatar(w, r, avatar)
}

func (a *API) deleteAvatar(w http.ResponseWriter, r *http.Request) { a.storeAvatar(w, r, nil) }

func (a *API) storeAvatar(w http.ResponseWriter, r *http.Request, data []byte) {
	user, _ := currentUser(r.Context())
	tag, err := a.DB.Exec(r.Context(), `UPDATE users SET avatar=$2,updated_at=now() WHERE id=$1 AND status='active'`, user.ID, data)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		writeError(w, r, http.StatusUnauthorized, "UNAUTHENTICATED", "account is unavailable")
		return
	}
	action := "update_avatar"
	if data == nil {
		action = "delete_avatar"
	}
	a.audit(r.Context(), &user.ID, action, "user", &user.ID, nil)
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) getAvatar(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	var data []byte
	w.Header().Set("Cache-Control", "private, no-store")
	err := a.DB.QueryRow(r.Context(), `SELECT avatar FROM users WHERE id=$1 AND status='active' AND avatar IS NOT NULL`, user.ID).Scan(&data)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, r, http.StatusNotFound, "AVATAR_NOT_FOUND", "avatar not set")
		return
	}
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", http.DetectContentType(data))
	_, _ = w.Write(data)
}
