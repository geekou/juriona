package httpapi

import (
	"bytes"
	"crypto/tls"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	stdmail "net/mail"
	"net/smtp"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message/mail"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type mailProfileInput struct {
	Provider          string `json:"provider"`
	Email             string `json:"email"`
	AuthorizationCode string `json:"authorizationCode"`
}

type mailPreset struct {
	imapHost string
	smtpHost string
}

var mailPresets = map[string]mailPreset{
	"qq":   {imapHost: "imap.qq.com", smtpHost: "smtp.qq.com"},
	"163":  {imapHost: "imap.163.com", smtpHost: "smtp.163.com"},
	"126":  {imapHost: "imap.126.com", smtpHost: "smtp.126.com"},
	"yeah": {imapHost: "imap.yeah.net", smtpHost: "smtp.yeah.net"},
}

func (a *API) getMailProfile(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	var id uuid.UUID
	var provider, email, imapHost, smtpHost string
	var imapPort, smtpPort int
	var credential []byte
	var enabled bool
	err := a.DB.QueryRow(r.Context(), `SELECT id,provider,email,imap_host,imap_port,smtp_host,smtp_port,credential_ciphertext,enabled FROM mail_profiles WHERE user_id=$1 ORDER BY updated_at DESC LIMIT 1`, user.ID).Scan(&id, &provider, &email, &imapHost, &imapPort, &smtpHost, &smtpPort, &credential, &enabled)
	if err == pgx.ErrNoRows {
		writeJSON(w, http.StatusOK, map[string]any{"configured": false})
		return
	}
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"configured": true, "id": id, "provider": provider, "email": email, "imapHost": imapHost, "imapPort": imapPort, "smtpHost": smtpHost, "smtpPort": smtpPort, "enabled": enabled, "credentialConfigured": len(credential) > 0})
}

func (a *API) updateMailProfile(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	var input mailProfileInput
	if err := decodeJSON(r, &input); err != nil || input.Email == "" || input.AuthorizationCode == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "provider, email and authorizationCode are required")
		return
	}
	parsedEmail, emailErr := stdmail.ParseAddress(strings.TrimSpace(input.Email))
	if emailErr != nil || parsedEmail.Address != strings.TrimSpace(input.Email) {
		writeError(w, r, http.StatusBadRequest, "INVALID_MAIL_ADDRESS", "email must be a single mailbox address")
		return
	}
	preset, ok := mailPresets[strings.ToLower(input.Provider)]
	if !ok {
		writeError(w, r, http.StatusBadRequest, "INVALID_PROVIDER", "provider must be qq, 163, 126 or yeah")
		return
	}
	ciphertext, keyVersion, err := a.sealSecret(r.Context(), input.AuthorizationCode)
	if err != nil {
		writeError(w, r, http.StatusServiceUnavailable, "ENCRYPTION_UNAVAILABLE", "credential encryption is not configured")
		return
	}
	var id uuid.UUID
	err = a.DB.QueryRow(r.Context(), `INSERT INTO mail_profiles(user_id,provider,email,imap_host,imap_port,smtp_host,smtp_port,credential_ciphertext,credential_key_version) VALUES($1,$2,$3,$4,993,$5,465,$6,$7) ON CONFLICT(user_id,email) DO UPDATE SET provider=EXCLUDED.provider,imap_host=EXCLUDED.imap_host,smtp_host=EXCLUDED.smtp_host,credential_ciphertext=EXCLUDED.credential_ciphertext,credential_key_version=EXCLUDED.credential_key_version,enabled=true,updated_at=now() RETURNING id`, user.ID, strings.ToLower(input.Provider), strings.TrimSpace(input.Email), preset.imapHost, preset.smtpHost, ciphertext, keyVersion).Scan(&id)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "update", "mail_profile", &id, map[string]any{"provider": input.Provider})
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "provider": input.Provider, "email": input.Email, "credentialConfigured": true})
}

func (a *API) deleteMailProfile(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	_, err := a.DB.Exec(r.Context(), `DELETE FROM mail_profiles WHERE user_id=$1`, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "delete", "mail_profile", &user.ID, nil)
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) mailCredentials(r *http.Request) (string, string, string, string, error) {
	user, _ := currentUser(r.Context())
	var email, imapHost, smtpHost string
	var imapPort, smtpPort int
	var ciphertext []byte
	var keyVersion string
	err := a.DB.QueryRow(r.Context(), `SELECT email,imap_host,imap_port,smtp_host,smtp_port,credential_ciphertext,coalesce(credential_key_version,'') FROM mail_profiles WHERE user_id=$1 AND enabled=true ORDER BY updated_at DESC LIMIT 1`, user.ID).Scan(&email, &imapHost, &imapPort, &smtpHost, &smtpPort, &ciphertext, &keyVersion)
	if err != nil {
		return "", "", "", "", err
	}
	code, err := a.openSecret(r.Context(), ciphertext, keyVersion)
	if err != nil {
		return "", "", "", "", err
	}
	return email, imapHost + ":" + strconv.Itoa(imapPort), smtpHost + ":" + strconv.Itoa(smtpPort), code, nil
}

func (a *API) listMailMessages(w http.ResponseWriter, r *http.Request) {
	email, imapAddr, _, code, err := a.mailCredentials(r)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "MAIL_NOT_CONFIGURED", "mail profile is not configured")
		return
	}
	client, err := imapclient.DialTLS(imapAddr, &imapclient.Options{Dialer: &net.Dialer{Timeout: 5 * time.Second}})
	if err != nil {
		writeError(w, r, http.StatusBadGateway, "MAIL_UNAVAILABLE", "failed to connect to IMAP")
		return
	}
	defer client.Close()
	if err := client.Login(email, code).Wait(); err != nil {
		writeError(w, r, http.StatusBadGateway, "MAIL_AUTH_FAILED", "mail authorization failed")
		return
	}
	selected, err := client.Select("INBOX", &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		writeError(w, r, http.StatusBadGateway, "MAIL_INBOX_FAILED", "failed to open inbox")
		return
	}
	if selected.NumMessages == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"items": []any{}})
		return
	}
	start := uint32(1)
	if selected.NumMessages > 20 {
		start = selected.NumMessages - 19
	}
	messages, err := client.Fetch(imap.SeqSetNum(start, selected.NumMessages), &imap.FetchOptions{Envelope: true}).Collect()
	if err != nil {
		writeError(w, r, http.StatusBadGateway, "MAIL_FETCH_FAILED", "failed to list messages")
		return
	}
	items := make([]map[string]any, 0, len(messages))
	for _, msg := range messages {
		if msg.Envelope == nil {
			continue
		}
		items = append(items, map[string]any{"sequence": msg.SeqNum, "subject": msg.Envelope.Subject, "date": msg.Envelope.Date, "from": mailAddresses(msg.Envelope.From), "to": mailAddresses(msg.Envelope.To)})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *API) getMailMessage(w http.ResponseWriter, r *http.Request) {
	sequence, err := strconv.ParseUint(chi.URLParam(r, "sequence"), 10, 32)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_SEQUENCE", "invalid message sequence")
		return
	}
	email, imapAddr, _, code, err := a.mailCredentials(r)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "MAIL_NOT_CONFIGURED", "mail profile is not configured")
		return
	}
	client, err := imapclient.DialTLS(imapAddr, &imapclient.Options{Dialer: &net.Dialer{Timeout: 5 * time.Second}})
	if err != nil {
		writeError(w, r, http.StatusBadGateway, "MAIL_UNAVAILABLE", "failed to connect to IMAP")
		return
	}
	defer client.Close()
	if err := client.Login(email, code).Wait(); err != nil {
		writeError(w, r, http.StatusBadGateway, "MAIL_AUTH_FAILED", "mail authorization failed")
		return
	}
	if _, err := client.Select("INBOX", &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		writeError(w, r, http.StatusBadGateway, "MAIL_INBOX_FAILED", "failed to open inbox")
		return
	}
	bodySection := &imap.FetchItemBodySection{}
	messages, err := client.Fetch(imap.SeqSetNum(uint32(sequence)), &imap.FetchOptions{Envelope: true, BodySection: []*imap.FetchItemBodySection{bodySection}}).Collect()
	if err != nil || len(messages) == 0 || messages[0].Envelope == nil {
		writeError(w, r, http.StatusNotFound, "MAIL_NOT_FOUND", "mail message not found")
		return
	}
	msg := messages[0].Envelope
	bodyText := ""
	if raw := messages[0].FindBodySection(bodySection); len(raw) > 0 {
		if reader, readErr := mail.CreateReader(bytes.NewReader(raw)); readErr == nil {
			for {
				part, partErr := reader.NextPart()
				if partErr == io.EOF {
					break
				}
				if partErr != nil {
					break
				}
				if _, ok := part.Header.(*mail.InlineHeader); ok {
					data, _ := io.ReadAll(io.LimitReader(part.Body, 512*1024))
					bodyText += string(data)
					if len(bodyText) >= 512*1024 {
						bodyText = bodyText[:512*1024]
						break
					}
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"sequence": sequence, "subject": msg.Subject, "date": msg.Date, "from": mailAddresses(msg.From), "to": mailAddresses(msg.To), "body": bodyText, "notice": "正文按需读取；附件和远程图片不自动下载"})
}

func (a *API) sendMailMessage(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	var input struct {
		To        []string `json:"to"`
		Cc        []string `json:"cc"`
		Subject   string   `json:"subject"`
		Body      string   `json:"body"`
		Confirmed bool     `json:"confirmed"`
	}
	if err := decodeJSON(r, &input); err != nil || len(input.To) == 0 || input.Subject == "" || input.Body == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "to, subject and body are required")
		return
	}
	if err := validateOutgoingMail(input.To, input.Cc, input.Subject); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_MAIL_ADDRESS", err.Error())
		return
	}
	if !input.Confirmed {
		writeError(w, r, http.StatusBadRequest, "MAIL_CONFIRMATION_REQUIRED", "sending email requires confirmed=true")
		return
	}
	email, _, smtpAddr, code, err := a.mailCredentials(r)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "MAIL_NOT_CONFIGURED", "mail profile is not configured")
		return
	}
	recipients := append(append([]string{}, input.To...), input.Cc...)
	auth := smtp.PlainAuth("", email, code, strings.Split(smtpAddr, ":")[0])
	ccHeader := ""
	if len(input.Cc) > 0 {
		ccHeader = "Cc: " + strings.Join(input.Cc, ", ") + "\r\n"
	}
	raw := []byte("From: " + email + "\r\nTo: " + strings.Join(input.To, ", ") + "\r\n" + ccHeader + "Subject: " + mime.QEncoding.Encode("UTF-8", input.Subject) + "\r\nContent-Type: text/plain; charset=UTF-8\r\n\r\n" + input.Body + "\r\n")
	host := strings.Split(smtpAddr, ":")[0]
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 8 * time.Second}, "tcp", smtpAddr, &tls.Config{ServerName: host})
	if err != nil {
		writeError(w, r, http.StatusBadGateway, "MAIL_SMTP_UNAVAILABLE", "failed to connect to SMTP")
		return
	}
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	client, err := smtp.NewClient(conn, host)
	if err != nil {
		conn.Close()
		writeError(w, r, http.StatusBadGateway, "MAIL_SMTP_UNAVAILABLE", "failed to create SMTP client")
		return
	}
	defer client.Close()
	if err := client.Auth(auth); err != nil {
		writeError(w, r, http.StatusBadGateway, "MAIL_AUTH_FAILED", "mail authorization failed")
		return
	}
	if err := client.Mail(email); err != nil {
		writeError(w, r, http.StatusBadGateway, "MAIL_SEND_FAILED", "failed to set sender")
		return
	}
	for _, recipient := range recipients {
		if err := client.Rcpt(recipient); err != nil {
			writeError(w, r, http.StatusBadGateway, "MAIL_SEND_FAILED", "failed to set recipient")
			return
		}
	}
	writer, err := client.Data()
	if err != nil {
		writeError(w, r, http.StatusBadGateway, "MAIL_SEND_FAILED", "failed to open message body")
		return
	}
	if _, err := writer.Write(raw); err != nil {
		writer.Close()
		writeError(w, r, http.StatusBadGateway, "MAIL_SEND_FAILED", "failed to write message")
		return
	}
	if err := writer.Close(); err != nil {
		writeError(w, r, http.StatusBadGateway, "MAIL_SEND_FAILED", "mail delivery status is unknown")
		return
	}
	_ = client.Quit()
	a.audit(r.Context(), &user.ID, "send", "mail", &user.ID, map[string]any{"recipient_count": len(recipients), "subject": input.Subject})
	writeJSON(w, http.StatusAccepted, map[string]any{"status": "submitted", "from": email, "to": input.To})
}

func validateOutgoingMail(to, cc []string, subject string) error {
	if strings.ContainsAny(subject, "\r\n") {
		return fmt.Errorf("subject contains invalid header characters")
	}
	for _, value := range append(append([]string{}, to...), cc...) {
		if strings.ContainsAny(value, "\r\n") {
			return fmt.Errorf("recipient contains invalid header characters")
		}
		parsed, err := stdmail.ParseAddress(strings.TrimSpace(value))
		if err != nil || parsed.Address != strings.TrimSpace(value) {
			return fmt.Errorf("invalid recipient address")
		}
	}
	return nil
}

func mailAddresses(addresses []imap.Address) []string {
	result := make([]string, 0, len(addresses))
	for _, address := range addresses {
		result = append(result, address.Mailbox+"@"+address.Host)
	}
	return result
}

var _ = fmt.Sprintf
