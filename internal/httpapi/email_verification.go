package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	signupCodeLifetime = 10 * time.Minute
	signupCodeCooldown = time.Minute
	signupCodeMaxTries = 5
)

type verificationRoundTripper func(*http.Request) (*http.Response, error)

func (f verificationRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func (a *API) emailVerificationClient() *http.Client {
	transport := a.verificationTransport
	if transport == nil {
		transport = externalHTTPClient(10 * time.Second).Transport
	}
	return &http.Client{
		Timeout:   10 * time.Second,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (a *API) sendEmailVerification(w http.ResponseWriter, r *http.Request) {
	var input struct {
		InvitationToken string `json:"invitationToken"`
		Email           string `json:"email"`
	}
	if err := decodeJSON(r, &input); err != nil || strings.TrimSpace(input.InvitationToken) == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "invitationToken and email are required")
		return
	}
	email, ok := normalizeEmail(input.Email)
	if !ok {
		writeError(w, r, http.StatusBadRequest, "INVALID_MAIL_ADDRESS", "provide a single email address up to 254 bytes")
		return
	}
	email = strings.ToLower(email)
	if a.Config.SpugMailTemplateCode == "" {
		writeError(w, r, http.StatusServiceUnavailable, "EMAIL_VERIFICATION_UNAVAILABLE", "email verification is not configured")
		return
	}
	var err error
	var exists bool
	code, err := newSignupVerificationCode()
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	ciphertext, keyVersion, err := a.sealSecret(r.Context(), code)
	if err != nil {
		writeError(w, r, http.StatusServiceUnavailable, "EMAIL_VERIFICATION_UNAVAILABLE", "email verification is not configured")
		return
	}
	tx, err := a.DB.Begin(r.Context())
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	var invitationID uuid.UUID
	err = tx.QueryRow(r.Context(), `SELECT id FROM invitations WHERE token_hash=$1 AND used_at IS NULL AND expires_at>now()`,
		tokenHash(strings.TrimSpace(input.InvitationToken))).Scan(&invitationID)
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
	if _, err := tx.Exec(r.Context(), `SELECT pg_advisory_xact_lock(hashtextextended('juriona.signup-email.' || $1, 0))`, email); err != nil {
		writeServerError(w, r, err)
		return
	}
	var invitationEmail *string
	err = tx.QueryRow(r.Context(), `SELECT email FROM invitations WHERE id=$1 AND token_hash=$2 AND used_at IS NULL AND expires_at>now() FOR UPDATE`,
		invitationID, tokenHash(strings.TrimSpace(input.InvitationToken))).Scan(&invitationEmail)
	if err == pgx.ErrNoRows {
		writeError(w, r, http.StatusBadRequest, "INVITATION_INVALID", "invitation is invalid or expired")
		return
	}
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if invitationEmail != nil && !strings.EqualFold(*invitationEmail, email) {
		writeError(w, r, http.StatusBadRequest, "INVITATION_EMAIL_MISMATCH", "email does not match invitation")
		return
	}
	if err := tx.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM users WHERE lower(email)=lower($1))`, email).Scan(&exists); err != nil {
		writeServerError(w, r, err)
		return
	}
	if exists {
		writeError(w, r, http.StatusConflict, "EMAIL_ALREADY_EXISTS", "email is already registered")
		return
	}
	var lastSentAt *time.Time
	err = tx.QueryRow(r.Context(), `SELECT greatest(
		(SELECT last_sent_at FROM signup_email_verifications WHERE email=$1),
		(SELECT last_sent_at FROM signup_email_invitation_limits WHERE invitation_id=$2)
	)`, email, invitationID).Scan(&lastSentAt)
	if err != nil && err != pgx.ErrNoRows {
		writeServerError(w, r, err)
		return
	}
	if lastSentAt != nil && time.Since(*lastSentAt) < signupCodeCooldown {
		writeError(w, r, http.StatusTooManyRequests, "VERIFICATION_RATE_LIMITED", "request another code after 60 seconds")
		return
	}
	var expiresAt, sentAt time.Time
	err = tx.QueryRow(r.Context(), `INSERT INTO signup_email_verifications(email,invitation_id,code_ciphertext,key_version,expires_at,last_sent_at,failed_attempts,consumed_at,updated_at)
		VALUES($1,$2,$3,$4,now()+($5::bigint*interval '1 microsecond'),now(),0,NULL,now())
		ON CONFLICT(email) DO UPDATE SET invitation_id=EXCLUDED.invitation_id,code_ciphertext=EXCLUDED.code_ciphertext,key_version=EXCLUDED.key_version,
			expires_at=EXCLUDED.expires_at,last_sent_at=EXCLUDED.last_sent_at,failed_attempts=0,consumed_at=NULL,updated_at=now()
		RETURNING expires_at,last_sent_at`,
		email, invitationID, ciphertext, keyVersion, signupCodeLifetime.Microseconds()).Scan(&expiresAt, &sentAt)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if _, err := tx.Exec(r.Context(), `INSERT INTO signup_email_invitation_limits(invitation_id,last_sent_at) VALUES($1,now())
		ON CONFLICT(invitation_id) DO UPDATE SET last_sent_at=EXCLUDED.last_sent_at`, invitationID); err != nil {
		writeServerError(w, r, err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeServerError(w, r, err)
		return
	}

	requestID, err := a.sendSpugEmailCode(r, email, code, "注册验证")
	if err != nil {
		_, _ = a.DB.Exec(r.Context(), `UPDATE signup_email_verifications SET consumed_at=now(),updated_at=now()
			WHERE email=$1 AND invitation_id=$2 AND code_ciphertext=$3 AND consumed_at IS NULL`, email, invitationID, ciphertext)
		writeError(w, r, http.StatusBadGateway, "EMAIL_VERIFICATION_SEND_FAILED", "email provider did not accept the verification message")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"email": email, "expiresAt": expiresAt.UTC(), "resendAfter": sentAt.Add(signupCodeCooldown).UTC(), "requestId": requestID,
	})
}

func newSignupVerificationCode() (string, error) {
	value, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", value.Int64()), nil
}

func (a *API) sendSpugEmailCode(r *http.Request, email, code, scene string) (string, error) {
	endpoint := "https://push.spug.cc/mail/" + url.PathEscape(a.Config.SpugMailTemplateCode)
	body, err := json.Marshal(map[string]string{"to": email, "scene": scene, "code": code, "minute": "10"})
	if err != nil {
		return "", err
	}
	request, err := http.NewRequestWithContext(r.Context(), http.MethodPost, endpoint, strings.NewReader(string(body)))
	if err != nil {
		return "", err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := a.emailVerificationClient().Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	if err != nil || len(data) == 64<<10 || response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("Spug email request failed")
	}
	var result struct {
		Code      int    `json:"code"`
		Message   string `json:"msg"`
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(data, &result); err != nil || result.Code != http.StatusOK || result.RequestID == "" {
		return "", fmt.Errorf("Spug email request was not accepted")
	}
	return result.RequestID, nil
}

func (a *API) checkSignupEmailCode(ctx context.Context, tx pgx.Tx, invitationID uuid.UUID, email, code string) (bool, error) {
	var ciphertext []byte
	var keyVersion string
	var expiresAt time.Time
	var failedAttempts int
	err := tx.QueryRow(ctx, `SELECT code_ciphertext,coalesce(key_version,''),expires_at,failed_attempts
		FROM signup_email_verifications WHERE email=$1 AND invitation_id=$2 AND consumed_at IS NULL FOR UPDATE`, email, invitationID).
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
		if _, err := tx.Exec(ctx, `UPDATE signup_email_verifications SET failed_attempts=failed_attempts+1,updated_at=now() WHERE email=$1 AND invitation_id=$2`, email, invitationID); err != nil {
			return false, err
		}
		return false, nil
	}
	return true, nil
}
