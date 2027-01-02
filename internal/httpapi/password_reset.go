package httpapi

import (
	"context"
	"crypto/subtle"
	"net/http"
	"strings"
	"time"

	"juriona/internal/security"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func (a *API) requestPasswordReset(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Email string `json:"email"`
	}
	if err := decodeJSON(r, &input); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "email is required")
		return
	}
	email, ok := normalizeEmail(input.Email)
	if !ok {
		writeError(w, r, http.StatusBadRequest, "INVALID_MAIL_ADDRESS", "provide a single email address up to 254 bytes")
		return
	}
	email = strings.ToLower(email)
	if a.Config.SpugMailTemplateCode == "" {
		writeError(w, r, http.StatusServiceUnavailable, "PASSWORD_RESET_UNAVAILABLE", "password reset email is not configured")
		return
	}

	ctx := r.Context()
	tx, err := a.DB.Begin(ctx)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('juriona.password-reset-email.' || $1, 0))`, email); err != nil {
		writeServerError(w, r, err)
		return
	}
	var accountExists bool
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE lower(email)=lower($1) AND status='active')`, email).Scan(&accountExists)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if !accountExists {
		// Do not reveal whether an email belongs to an account.
		if err := tx.Commit(ctx); err != nil {
			writeServerError(w, r, err)
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "accepted"})
		return
	}
	var lastSentAt *time.Time
	err = tx.QueryRow(ctx, `SELECT last_sent_at FROM password_reset_email_verifications WHERE email=$1 FOR UPDATE`, email).Scan(&lastSentAt)
	if err != nil && err != pgx.ErrNoRows {
		writeServerError(w, r, err)
		return
	}
	if lastSentAt != nil && time.Since(*lastSentAt) < signupCodeCooldown {
		if err := tx.Commit(ctx); err != nil {
			writeServerError(w, r, err)
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "accepted"})
		return
	}
	code, err := newSignupVerificationCode()
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	ciphertext, keyVersion, err := a.sealSecret(ctx, code)
	if err != nil {
		writeError(w, r, http.StatusServiceUnavailable, "PASSWORD_RESET_UNAVAILABLE", "password reset email is not configured")
		return
	}
	_, err = tx.Exec(ctx, `INSERT INTO password_reset_email_verifications(email,code_ciphertext,key_version,expires_at,last_sent_at,failed_attempts,consumed_at,updated_at)
		VALUES($1,$2,$3,now()+($4::bigint*interval '1 microsecond'),now(),0,NULL,now())
		ON CONFLICT(email) DO UPDATE SET code_ciphertext=EXCLUDED.code_ciphertext,key_version=EXCLUDED.key_version,
			expires_at=EXCLUDED.expires_at,last_sent_at=EXCLUDED.last_sent_at,failed_attempts=0,consumed_at=NULL,updated_at=now()`,
		email, ciphertext, keyVersion, signupCodeLifetime.Microseconds())
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeServerError(w, r, err)
		return
	}
	_, err = a.sendSpugEmailCode(r, email, code, "密码重置")
	if err != nil {
		_, _ = a.DB.Exec(ctx, `UPDATE password_reset_email_verifications SET consumed_at=now(),updated_at=now()
			WHERE email=$1 AND code_ciphertext=$2 AND consumed_at IS NULL`, email, ciphertext)
		a.Logger.Error("send password reset email", "error", err)
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "accepted"})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "accepted"})
}

func (a *API) confirmPasswordReset(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Email                 string `json:"email"`
		EmailVerificationCode string `json:"emailVerificationCode"`
		NewPassword            string `json:"newPassword"`
	}
	if err := decodeJSON(r, &input); err != nil || input.NewPassword == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "email, emailVerificationCode and newPassword are required")
		return
	}
	email, ok := normalizeEmail(input.Email)
	if !ok {
		writeError(w, r, http.StatusBadRequest, "INVALID_MAIL_ADDRESS", "provide a single email address up to 254 bytes")
		return
	}
	if len(input.EmailVerificationCode) != 6 || !allDigits(input.EmailVerificationCode) {
		writeError(w, r, http.StatusBadRequest, "PASSWORD_RESET_CODE_REQUIRED", "a six-digit password reset code is required")
		return
	}
	if len([]rune(input.NewPassword)) < 10 || strings.TrimSpace(input.NewPassword) == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_PASSWORD", "choose a nonblank password of at least 10 characters")
		return
	}
	email = strings.ToLower(email)
	passwordHash, ok := security.HashPassword(input.NewPassword)
	if !ok {
		writeError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "could not set password")
		return
	}
	ctx := r.Context()
	tx, err := a.DB.Begin(ctx)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('juriona.password-reset-email.' || $1, 0))`, email); err != nil {
		writeServerError(w, r, err)
		return
	}
	valid, err := a.checkPasswordResetCode(ctx, tx, email, input.EmailVerificationCode)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if !valid {
		if err := tx.Commit(ctx); err != nil {
			writeServerError(w, r, err)
			return
		}
		writeError(w, r, http.StatusBadRequest, "PASSWORD_RESET_CODE_INVALID", "password reset code is invalid or expired")
		return
	}
	var userID uuid.UUID
	err = tx.QueryRow(ctx, `SELECT id FROM users WHERE lower(email)=lower($1) AND status='active' FOR UPDATE`, email).Scan(&userID)
	if err == pgx.ErrNoRows {
		if err := tx.Commit(ctx); err != nil {
			writeServerError(w, r, err)
			return
		}
		writeError(w, r, http.StatusBadRequest, "PASSWORD_RESET_CODE_INVALID", "password reset code is invalid or expired")
		return
	}
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if _, err := tx.Exec(ctx, `UPDATE users SET password_hash=$1,updated_at=now() WHERE id=$2`, passwordHash, userID); err != nil {
		writeServerError(w, r, err)
		return
	}
	if _, err := tx.Exec(ctx, `UPDATE auth_sessions SET revoked_at=now() WHERE user_id=$1 AND revoked_at IS NULL`, userID); err != nil {
		writeServerError(w, r, err)
		return
	}
	if _, err := tx.Exec(ctx, `UPDATE password_reset_email_verifications SET consumed_at=now(),updated_at=now()
		WHERE email=$1 AND consumed_at IS NULL`, email); err != nil {
		writeServerError(w, r, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(ctx, &userID, "password_reset", "user", &userID, nil)
	writeJSON(w, http.StatusOK, map[string]any{"status": "password_reset"})
}

func (a *API) checkPasswordResetCode(ctx context.Context, tx pgx.Tx, email, code string) (bool, error) {
	var ciphertext []byte
	var keyVersion string
	var expiresAt time.Time
	var failedAttempts int
	err := tx.QueryRow(ctx, `SELECT code_ciphertext,coalesce(key_version,''),expires_at,failed_attempts
		FROM password_reset_email_verifications WHERE email=$1 AND consumed_at IS NULL FOR UPDATE`, email).
		Scan(&ciphertext, &keyVersion, &expiresAt, &failedAttempts)
	if err == pgx.ErrNoRows || (err == nil && (time.Now().After(expiresAt) || failedAttempts >= signupCodeMaxTries)) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	expected, err := a.openSecret(ctx, ciphertext, keyVersion)
	if err != nil {
		return false, err
	}
	if subtle.ConstantTimeCompare([]byte(expected), []byte(code)) != 1 {
		if _, err := tx.Exec(ctx, `UPDATE password_reset_email_verifications SET failed_attempts=failed_attempts+1,updated_at=now() WHERE email=$1`, email); err != nil {
			return false, err
		}
		return false, nil
	}
	return true, nil
}
