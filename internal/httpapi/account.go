package httpapi

import (
	"net/http"
	"strings"
	"unicode/utf8"

	"juriona/internal/security"

	"github.com/jackc/pgx/v5"
)

const passwordCredential = "password_hash"

func (a *API) changeEmail(w http.ResponseWriter, r *http.Request) {
	var in struct {
		CurrentPassword string `json:"currentPassword"`
		Email           string `json:"email"`
	}
	if err := decodeJSON(r, &in); err != nil || in.CurrentPassword == "" || strings.TrimSpace(in.Email) == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "currentPassword and email are required")
		return
	}
	email, ok := normalizeEmail(in.Email)
	if !ok {
		writeError(w, r, http.StatusBadRequest, "INVALID_MAIL_ADDRESS", "provide a single email address up to 254 bytes")
		return
	}
	a.updateCredentials(w, r, in.CurrentPassword, emailIdentifier, email)
}

func (a *API) changePhone(w http.ResponseWriter, r *http.Request) {
	var in struct {
		CurrentPassword string `json:"currentPassword"`
		Phone           string `json:"phone"`
	}
	if err := decodeJSON(r, &in); err != nil || in.CurrentPassword == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "currentPassword and phone are required")
		return
	}
	phone, ok := normalizePhone(in.Phone)
	if !ok {
		writeError(w, r, http.StatusBadRequest, "INVALID_PHONE", "provide a mainland China mobile number or an international phone number")
		return
	}
	a.updateCredentials(w, r, in.CurrentPassword, phoneIdentifier, phone)
}

func (a *API) changeUsername(w http.ResponseWriter, r *http.Request) {
	var in struct {
		CurrentPassword string `json:"currentPassword"`
		Username        string `json:"username"`
	}
	if err := decodeJSON(r, &in); err != nil || in.CurrentPassword == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "currentPassword and username are required")
		return
	}
	username, ok := normalizeUsername(in.Username)
	if !ok {
		writeError(w, r, http.StatusBadRequest, "INVALID_USERNAME", "username must be 2 to 32 characters and contain a letter")
		return
	}
	a.updateCredentials(w, r, in.CurrentPassword, usernameIdentifier, username)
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
	a.updateCredentials(w, r, in.CurrentPassword, passwordCredential, in.NewPassword)
}

// Do expensive password work outside the transaction, then check the
// password snapshot and session under lock before changing a single field.
func (a *API) updateCredentials(w http.ResponseWriter, r *http.Request, current string, field credentialField, value string) {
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
	action := "change_" + string(field)
	if field == passwordCredential {
		var ok bool
		value, ok = security.HashPassword(value)
		if !ok {
			writeError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "could not update password")
			return
		}
		action = "change_password"
	}
	tx, err := a.DB.Begin(ctx)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(ctx)
	// Always lock the account before its sessions, as in administrator disable.
	var account User
	err = tx.QueryRow(ctx, `SELECT `+userColumns+` FROM users u WHERE u.id=$1 AND u.status='active' AND u.password_hash=$2 FOR UPDATE`, user.ID, oldHash).Scan(account.scanTargets()...)
	if err == nil {
		var valid bool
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
	var unchanged bool
	var update string
	switch field {
	case emailIdentifier:
		unchanged = strings.EqualFold(value, account.Email)
		update = `UPDATE users SET email=$2,updated_at=now() WHERE id=$1`
	case phoneIdentifier:
		unchanged = value == account.Phone
		update = `UPDATE users SET phone=$2,updated_at=now() WHERE id=$1`
	case usernameIdentifier:
		unchanged = value == account.Username
		update = `UPDATE users SET username=$2,updated_at=now() WHERE id=$1`
	case passwordCredential:
		update = `UPDATE users SET password_hash=$2,updated_at=now() WHERE id=$1`
	}
	if unchanged {
		writeError(w, r, http.StatusBadRequest, strings.ToUpper(string(field))+"_UNCHANGED", "provide a different "+string(field))
		return
	}
	_, err = tx.Exec(ctx, update, user.ID, value)
	if writeIdentifierConflict(w, r, err) {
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
