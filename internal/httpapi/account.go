package httpapi

import (
	"errors"
	"net/http"
	"net/mail"
	"strings"
	"unicode/utf8"

	"juriona/internal/security"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func (a *API) changeEmail(w http.ResponseWriter, r *http.Request) {
	var in struct {
		CurrentPassword string `json:"currentPassword"`
		Email           string `json:"email"`
	}
	if err := decodeJSON(r, &in); err != nil || in.CurrentPassword == "" || strings.TrimSpace(in.Email) == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "currentPassword and email are required")
		return
	}
	email := strings.TrimSpace(in.Email)
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Address != email || len(email) > 254 {
		writeError(w, r, http.StatusBadRequest, "INVALID_MAIL_ADDRESS", "provide a single email address up to 254 bytes")
		return
	}
	user, _ := currentUser(r.Context())
	if strings.EqualFold(email, user.Email) {
		writeError(w, r, http.StatusBadRequest, "EMAIL_UNCHANGED", "provide a different email address")
		return
	}
	a.updateCredentials(w, r, in.CurrentPassword, email, "")
}

func (a *API) changePassword(w http.ResponseWriter, r *http.Request) {
	var in struct {
		CurrentPassword string `json:"currentPassword"`
		NewPassword     string `json:"newPassword"`
	}
	if err := decodeJSON(r, &in); err != nil || in.CurrentPassword == "" || in.NewPassword == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "currentPassword and newPassword are required")
		return
	}
	if utf8.RuneCountInString(in.NewPassword) < 10 || strings.TrimSpace(in.NewPassword) == "" || in.NewPassword == in.CurrentPassword {
		writeError(w, r, http.StatusBadRequest, "INVALID_PASSWORD", "choose a different, nonblank password of at least 10 characters")
		return
	}
	a.updateCredentials(w, r, in.CurrentPassword, "", in.NewPassword)
}

// The two handlers supply exactly one replacement. Do expensive password work
// outside the transaction, then check the snapshot and session under lock.
func (a *API) updateCredentials(w http.ResponseWriter, r *http.Request, current, email, password string) {
	ctx := r.Context()
	user, _ := currentUser(ctx)
	var oldHash string
	err := a.DB.QueryRow(ctx, `SELECT password_hash FROM users WHERE id=$1 AND status='active'`, user.ID).Scan(&oldHash)
	if err == pgx.ErrNoRows {
		writeError(w, r, http.StatusUnauthorized, "UNAUTHENTICATED", "account is unavailable")
		return
	}
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if !security.VerifyPassword(current, oldHash) {
		writeError(w, r, http.StatusForbidden, "INVALID_CURRENT_PASSWORD", "current password is incorrect")
		return
	}
	action := "change_email"
	newHash := oldHash
	if password != "" {
		var ok bool
		newHash, ok = security.HashPassword(password)
		if !ok {
			writeError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "could not update password")
			return
		}
		action = "change_password"
		email = user.Email
	}
	tx, err := a.DB.Begin(ctx)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(ctx)
	// Always lock the account before its sessions, as in administrator disable.
	var valid bool
	err = tx.QueryRow(ctx, `SELECT true FROM users WHERE id=$1 AND status='active' AND password_hash=$2 AND email=$3 FOR UPDATE`, user.ID, oldHash, user.Email).Scan(&valid)
	if err == nil {
		token := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		err = tx.QueryRow(ctx, `SELECT true FROM auth_sessions WHERE user_id=$1 AND access_token_hash=$2 AND revoked_at IS NULL AND access_expires_at>clock_timestamp() FOR UPDATE`, user.ID, tokenHash(token)).Scan(&valid)
	}
	if err == pgx.ErrNoRows {
		writeError(w, r, http.StatusUnauthorized, "UNAUTHENTICATED", "sign in again")
		return
	}
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	_, err = tx.Exec(ctx, `UPDATE users SET email=$2,password_hash=$3,updated_at=now() WHERE id=$1`, user.ID, email, newHash)
	var dbErr *pgconn.PgError
	if errors.As(err, &dbErr) && dbErr.Code == "23505" && dbErr.ConstraintName == "users_email_lower_idx" {
		writeError(w, r, http.StatusConflict, "EMAIL_ALREADY_EXISTS", "email is already registered")
		return
	}
	if err == nil {
		_, err = tx.Exec(ctx, `UPDATE auth_sessions SET revoked_at=now() WHERE user_id=$1 AND revoked_at IS NULL`, user.ID)
	}
	if err == nil {
		_, err = tx.Exec(ctx, `INSERT INTO audit_events(actor_id,action,resource_type,resource_id,request_id) VALUES($1,$2,'user',$1,$3)`, user.ID, action, requestID(ctx))
	}
	if err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
