package httpapi

import (
	"context"
	"net/http"
	stdmail "net/mail"
	"strings"
	"time"

	"juriona/internal/security"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type loginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

type registerRequest struct {
	InvitationToken string `json:"invitationToken"`
	Email           string `json:"email"`
	DisplayName     string `json:"displayName"`
	Password        string `json:"password"`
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
	if err := decodeJSON(r, &request); err != nil || strings.TrimSpace(request.Email) == "" || request.Password == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "email and password are required")
		return
	}
	var user User
	var passwordHash string
	err := a.DB.QueryRow(r.Context(), `SELECT id, email, display_name, role, status, password_hash FROM users WHERE lower(email) = lower($1)`, strings.TrimSpace(request.Email)).Scan(
		&user.ID, &user.Email, &user.DisplayName, &user.Role, &user.Status, &passwordHash)
	if err != nil && err != pgx.ErrNoRows {
		writeServerError(w, r, err)
		return
	}
	if err == pgx.ErrNoRows || user.Status != "active" || !security.VerifyPassword(request.Password, passwordHash) {
		writeError(w, r, http.StatusUnauthorized, "INVALID_CREDENTIALS", "email or password is incorrect")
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
	err = tx.QueryRow(r.Context(), `SELECT display_name,role,avatar IS NOT NULL,is_admin FROM users
 WHERE id=$1 AND email=$2 AND password_hash=$3 AND status='active' FOR SHARE`, user.ID, user.Email, passwordHash).Scan(&user.DisplayName, &user.Role, &user.HasAvatar, &user.IsAdmin)
	if err == pgx.ErrNoRows {
		writeError(w, r, http.StatusUnauthorized, "INVALID_CREDENTIALS", "email or password is incorrect")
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
		SELECT s.id, u.id, u.email, u.display_name, u.role, u.status, u.avatar IS NOT NULL, u.is_admin
		FROM auth_sessions s JOIN users u ON u.id = s.user_id
		WHERE s.refresh_token_hash = $1 AND s.revoked_at IS NULL
		AND s.refresh_expires_at > now() AND u.status = 'active' FOR UPDATE OF s`, tokenHash(request.RefreshToken)).Scan(
		&sessionID, &user.ID, &user.Email, &user.DisplayName, &user.Role, &user.Status, &user.HasAvatar, &user.IsAdmin)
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
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "invitationToken, email, displayName and password are required")
		return
	}
	request.Email = strings.TrimSpace(request.Email)
	request.DisplayName = strings.TrimSpace(request.DisplayName)
	if request.InvitationToken == "" || request.Email == "" || request.DisplayName == "" || request.Password == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "invitationToken, email, displayName and password are required")
		return
	}
	parsedEmail, emailErr := stdmail.ParseAddress(request.Email)
	if emailErr != nil || parsedEmail.Address != request.Email {
		writeError(w, r, http.StatusBadRequest, "INVALID_MAIL_ADDRESS", "email must be a single mailbox address")
		return
	}
	passwordHash, ok := security.HashPassword(request.Password)
	if !ok {
		writeError(w, r, http.StatusBadRequest, "INVALID_PASSWORD", "password must contain at least 10 characters")
		return
	}
	tx, err := a.DB.Begin(r.Context())
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	var invitationID uuid.UUID
	var invitationEmail string
	err = tx.QueryRow(r.Context(), `SELECT id, email FROM invitations WHERE token_hash = $1 AND used_at IS NULL AND expires_at > now() FOR UPDATE`, tokenHash(request.InvitationToken)).Scan(&invitationID, &invitationEmail)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVITATION_INVALID", "invitation is invalid or expired")
		return
	}
	if !strings.EqualFold(invitationEmail, request.Email) {
		writeError(w, r, http.StatusBadRequest, "INVITATION_EMAIL_MISMATCH", "email does not match invitation")
		return
	}
	var user User
	err = tx.QueryRow(r.Context(), `INSERT INTO users(email, display_name, password_hash, role) VALUES($1,$2,$3,'lawyer') RETURNING id, email, display_name, role, status`, request.Email, request.DisplayName, passwordHash).Scan(&user.ID, &user.Email, &user.DisplayName, &user.Role, &user.Status)
	if err != nil {
		if strings.Contains(err.Error(), "users_email_lower_idx") {
			writeError(w, r, http.StatusConflict, "EMAIL_ALREADY_EXISTS", "email is already registered")
			return
		}
		writeServerError(w, r, err)
		return
	}
	if _, err := tx.Exec(r.Context(), `UPDATE invitations SET used_at = now() WHERE id = $1`, invitationID); err != nil {
		writeServerError(w, r, err)
		return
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
