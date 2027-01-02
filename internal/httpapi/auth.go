package httpapi

import (
	"context"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"juriona/internal/security"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type loginRequest struct {
	Identifier string `json:"identifier,omitempty"`
	Email      string `json:"email,omitempty"`
	Phone      string `json:"phone,omitempty"`
	Username   string `json:"username,omitempty"`
	Password   string `json:"password"`
}

type registerRequest struct {
	InvitationToken string `json:"invitationToken"`
	accountIdentifiers
	EmailVerificationCode string `json:"emailVerificationCode"`
	DisplayName           string `json:"displayName"`
	Password              string `json:"password"`
}

type tokenResponse struct {
	AccessToken      string    `json:"accessToken"`
	RefreshToken     string    `json:"refreshToken"`
	AccessExpiresAt  time.Time `json:"accessExpiresAt"`
	RefreshExpiresAt time.Time `json:"refreshExpiresAt"`
	User             User      `json:"user"`
}

func (a *API) login(w http.ResponseWriter, r *http.Request) {
	var request loginRequest
	if err := decodeJSON(r, &request); err != nil || request.Password == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "a login identifier and password are required")
		return
	}
	kind, value, ok := lookupIdentifier(request.Identifier, request.Email, request.Phone, request.Username)
	if !ok {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "provide one valid login identifier")
		return
	}
	var user User
	var passwordHash string
	err := a.DB.QueryRow(r.Context(), `SELECT u.id, u.password_hash FROM users u WHERE `+kind.predicate()+` AND u.status='active'`, value).Scan(&user.ID, &passwordHash)
	if err != nil && err != pgx.ErrNoRows {
		writeServerError(w, r, err)
		return
	}
	if err == pgx.ErrNoRows || !security.VerifyPassword(request.Password, passwordHash) {
		writeError(w, r, http.StatusUnauthorized, "INVALID_CREDENTIALS", "identifier or password is incorrect")
		return
	}
	// Recheck the verified credentials under a shared row lock. A concurrent
	// change must either revoke this new session or prevent its creation.
	tx, err := a.DB.Begin(r.Context())
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	err = tx.QueryRow(r.Context(), `SELECT `+userColumns+` FROM users u WHERE `+kind.predicate()+`
 AND u.id=$2 AND u.password_hash=$3 AND u.status='active' FOR SHARE`, value, user.ID, passwordHash).Scan(user.scanTargets()...)
	if err == pgx.ErrNoRows {
		writeError(w, r, http.StatusUnauthorized, "INVALID_CREDENTIALS", "identifier or password is incorrect")
		return
	}
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	response, err := createSessionWithExecutor(r.Context(), tx, user, a.Config.AccessTokenTTL, a.Config.RefreshTokenTTL)
	if err == nil {
		err = tx.Commit(r.Context())
	}
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "login", "user", &user.ID, nil)
	writeJSON(w, http.StatusOK, response)
}

func (a *API) createSession(r *http.Request, user User) (tokenResponse, error) {
	return createSessionWithExecutor(r.Context(), a.DB, user, a.Config.AccessTokenTTL, a.Config.RefreshTokenTTL)
}

type sessionExecutor interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

func createSessionWithExecutor(ctx context.Context, executor sessionExecutor, user User, accessTTL, refreshTTL time.Duration) (tokenResponse, error) {
	accessToken, err := newToken()
	if err != nil {
		return tokenResponse{}, err
	}
	refreshToken, err := newToken()
	if err != nil {
		return tokenResponse{}, err
	}
	now := time.Now().UTC()
	accessExpiresAt := now.Add(accessTTL)
	refreshExpiresAt := now.Add(refreshTTL)
	_, err = executor.Exec(ctx, `
		INSERT INTO auth_sessions(user_id, access_token_hash, refresh_token_hash, access_expires_at, refresh_expires_at)
		VALUES($1, $2, $3, $4, $5)`, user.ID, tokenHash(accessToken), tokenHash(refreshToken), accessExpiresAt, refreshExpiresAt)
	if err != nil {
		return tokenResponse{}, err
	}
	return tokenResponse{AccessToken: accessToken, RefreshToken: refreshToken, AccessExpiresAt: accessExpiresAt, RefreshExpiresAt: refreshExpiresAt, User: user}, nil
}

func (a *API) refresh(w http.ResponseWriter, r *http.Request) {
	var request struct {
		RefreshToken string `json:"refreshToken"`
	}
	if err := decodeJSON(r, &request); err != nil || request.RefreshToken == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "refreshToken is required")
		return
	}
	tx, err := a.DB.Begin(r.Context())
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	var user User
	var sessionID uuid.UUID
	err = tx.QueryRow(r.Context(), `
		SELECT s.id, `+userColumns+`
		FROM auth_sessions s JOIN users u ON u.id = s.user_id
		WHERE s.refresh_token_hash = $1 AND s.revoked_at IS NULL
		AND s.refresh_expires_at > now() AND u.status = 'active' FOR UPDATE OF s`, tokenHash(request.RefreshToken)).Scan(
		append([]any{&sessionID}, user.scanTargets()...)...)
	if err != nil {
		writeError(w, r, http.StatusUnauthorized, "INVALID_REFRESH_TOKEN", "refresh token is invalid or expired")
		return
	}
	accessToken, err := newToken()
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	refreshToken, err := newToken()
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	now := time.Now().UTC()
	accessExpiresAt := now.Add(a.Config.AccessTokenTTL)
	refreshExpiresAt := now.Add(a.Config.RefreshTokenTTL)
	_, err = tx.Exec(r.Context(), `UPDATE auth_sessions SET access_token_hash = $1, refresh_token_hash = $2, access_expires_at = $3, refresh_expires_at = $4, last_seen_at = now() WHERE id = $5`, tokenHash(accessToken), tokenHash(refreshToken), accessExpiresAt, refreshExpiresAt, sessionID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeServerError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, tokenResponse{AccessToken: accessToken, RefreshToken: refreshToken, AccessExpiresAt: accessExpiresAt, RefreshExpiresAt: refreshExpiresAt, User: user})
}

func (a *API) logout(w http.ResponseWriter, r *http.Request) {
	header := r.Header.Get("Authorization")
	if strings.HasPrefix(header, "Bearer ") {
		_, _ = a.DB.Exec(r.Context(), `UPDATE auth_sessions SET revoked_at = now() WHERE access_token_hash = $1`, tokenHash(strings.TrimSpace(strings.TrimPrefix(header, "Bearer "))))
	}
	user, _ := currentUser(r.Context())
	a.audit(r.Context(), &user.ID, "logout", "user", &user.ID, nil)
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) register(w http.ResponseWriter, r *http.Request) {
	var request registerRequest
	if err := decodeJSON(r, &request); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "invalid registration request")
		return
	}
	request.InvitationToken = strings.TrimSpace(request.InvitationToken)
	request.DisplayName = strings.TrimSpace(request.DisplayName)
	request.Email = strings.TrimSpace(request.Email)
	request.Phone = strings.TrimSpace(request.Phone)
	request.Username = strings.TrimSpace(request.Username)
	if request.InvitationToken == "" || request.DisplayName == "" || request.Password == "" || request.Email == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "invitationToken, email, displayName and password are required")
		return
	}
	if request.Email != "" {
		if _, ok := normalizeEmail(request.Email); !ok {
			writeError(w, r, http.StatusBadRequest, "INVALID_MAIL_ADDRESS", "provide a single email address up to 254 bytes")
			return
		}
		if len(request.EmailVerificationCode) != 6 || !allDigits(request.EmailVerificationCode) {
			writeError(w, r, http.StatusBadRequest, "EMAIL_VERIFICATION_REQUIRED", "a six-digit email verification code is required")
			return
		}
	} else if request.EmailVerificationCode != "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "emailVerificationCode requires an email")
		return
	}
	if request.Phone != "" {
		var ok bool
		if request.Phone, ok = normalizePhone(request.Phone); !ok {
			writeError(w, r, http.StatusBadRequest, "INVALID_PHONE", "provide a mainland China mobile number or an international phone number")
			return
		}
	}
	if request.Username != "" {
		if _, ok := normalizeUsername(request.Username); !ok {
			writeError(w, r, http.StatusBadRequest, "INVALID_USERNAME", "username must be 2 to 32 characters and contain a letter")
			return
		}
	}
	if utf8.RuneCountInString(request.Password) < 10 || strings.TrimSpace(request.Password) == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_PASSWORD", "choose a nonblank password of at least 10 characters")
		return
	}
	passwordHash, ok := security.HashPassword(request.Password)
	if !ok {
		writeError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "could not set password")
		return
	}
	tx, err := a.DB.Begin(r.Context())
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	var invitationID uuid.UUID
	err = tx.QueryRow(r.Context(), `SELECT id FROM invitations WHERE token_hash=$1 AND used_at IS NULL AND expires_at>now()`, tokenHash(request.InvitationToken)).Scan(&invitationID)
	if err == pgx.ErrNoRows {
		writeError(w, r, http.StatusBadRequest, "INVITATION_INVALID", "invitation is invalid or expired")
		return
	}
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if _, err := tx.Exec(r.Context(), `SELECT pg_advisory_xact_lock(hashtextextended('juriona.signup-invitation.' || $1, 0))`, invitationID.String()); err != nil {
		writeServerError(w, r, err)
		return
	}
	if request.Email != "" {
		if _, err := tx.Exec(r.Context(), `SELECT pg_advisory_xact_lock(hashtextextended('juriona.signup-email.' || $1, 0))`, strings.ToLower(request.Email)); err != nil {
			writeServerError(w, r, err)
			return
		}
	}
	var invitationEmail *string
	err = tx.QueryRow(r.Context(), `SELECT email FROM invitations WHERE id=$1 AND token_hash=$2 AND used_at IS NULL AND expires_at>now() FOR UPDATE`, invitationID, tokenHash(request.InvitationToken)).Scan(&invitationEmail)
	if err == pgx.ErrNoRows {
		writeError(w, r, http.StatusBadRequest, "INVITATION_INVALID", "invitation is invalid or expired")
		return
	}
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if invitationEmail != nil && !strings.EqualFold(*invitationEmail, request.Email) {
		writeError(w, r, http.StatusBadRequest, "INVITATION_EMAIL_MISMATCH", "email does not match invitation")
		return
	}
	if request.Email != "" {
		valid, checkErr := a.checkSignupEmailCode(r.Context(), tx, invitationID, strings.ToLower(request.Email), request.EmailVerificationCode)
		if checkErr != nil {
			writeServerError(w, r, checkErr)
			return
		}
		if !valid {
			if err := tx.Commit(r.Context()); err != nil {
				writeServerError(w, r, err)
				return
			}
			writeError(w, r, http.StatusBadRequest, "EMAIL_VERIFICATION_INVALID", "email verification code is invalid or expired")
			return
		}
	}
	var user User
	err = tx.QueryRow(r.Context(), `INSERT INTO users AS u (email,phone,username,display_name,password_hash,role)
 VALUES(NULLIF($1,''),NULLIF($2,''),NULLIF($3,''),$4,$5,'lawyer') RETURNING `+userColumns,
		request.Email, request.Phone, request.Username, request.DisplayName, passwordHash).Scan(user.scanTargets()...)
	if err != nil {
		if !writeIdentifierConflict(w, r, err) {
			writeServerError(w, r, err)
		}
		return
	}
	if _, err := tx.Exec(r.Context(), `UPDATE invitations SET used_at = now() WHERE id = $1`, invitationID); err != nil {
		writeServerError(w, r, err)
		return
	}
	if request.Email != "" {
		if _, err := tx.Exec(r.Context(), `UPDATE signup_email_verifications SET consumed_at=now(),updated_at=now()
			WHERE email=$1 AND invitation_id=$2 AND consumed_at IS NULL`, strings.ToLower(request.Email), invitationID); err != nil {
			writeServerError(w, r, err)
			return
		}
	}
	response, err := createSessionWithExecutor(r.Context(), tx, user, a.Config.AccessTokenTTL, a.Config.RefreshTokenTTL)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "register", "user", &user.ID, nil)
	writeJSON(w, http.StatusCreated, response)
}

func (a *API) me(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	writeJSON(w, http.StatusOK, user)
}

func (a *API) updateMe(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	var request struct {
		DisplayName string `json:"displayName"`
	}
	if err := decodeJSON(r, &request); err != nil || strings.TrimSpace(request.DisplayName) == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "displayName is required")
		return
	}
	if _, err := a.DB.Exec(r.Context(), `UPDATE users SET display_name = $1, updated_at = now() WHERE id = $2`, strings.TrimSpace(request.DisplayName), user.ID); err != nil {
		writeServerError(w, r, err)
		return
	}
	user.DisplayName = strings.TrimSpace(request.DisplayName)
	a.audit(r.Context(), &user.ID, "update", "user", &user.ID, map[string]any{"fields": []string{"display_name"}})
	writeJSON(w, http.StatusOK, user)
}
