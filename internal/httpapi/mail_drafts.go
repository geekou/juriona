package httpapi

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/smtp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type mailDraftInput struct {
	CaseID  *uuid.UUID `json:"caseId"`
	To      []string   `json:"to"`
	Cc      []string   `json:"cc"`
	Subject string     `json:"subject"`
	Body    string     `json:"body"`
}

func (a *API) listMailDrafts(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	_, _ = a.DB.Exec(r.Context(), `UPDATE mail_drafts SET status='draft',sending_started_at=NULL,sending_token=NULL,updated_at=now() WHERE user_id=$1 AND status='sending' AND sending_started_at < now()-interval '2 minutes'`, user.ID)
	rows, err := a.DB.Query(r.Context(), `SELECT id,case_id,to_addresses,cc_addresses,subject,body,status,created_at,updated_at FROM mail_drafts WHERE user_id=$1 AND status IN ('draft','sending','sent','sent_unknown') ORDER BY updated_at DESC LIMIT 100`, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id uuid.UUID
		var caseID *uuid.UUID
		var to, cc []byte
		var subject, body, status string
		var created, updated time.Time
		if err := rows.Scan(&id, &caseID, &to, &cc, &subject, &body, &status, &created, &updated); err != nil {
			writeServerError(w, r, err)
			return
		}
		if caseID != nil && !a.caseAccessForOwnerOrCollaborator(r, user.ID, *caseID) {
			continue
		}
		items = append(items, map[string]any{"id": id, "caseId": caseID, "to": jsonRaw(to), "cc": jsonRaw(cc), "subject": subject, "body": body, "status": status, "createdAt": created, "updatedAt": updated})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *API) createMailDraft(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	var input mailDraftInput
	if err := decodeJSON(r, &input); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "invalid mail draft")
		return
	}
	if input.CaseID != nil && !a.caseAccessForOwnerOrCollaborator(r, user.ID, *input.CaseID) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "case not found")
		return
	}
	if err := validateOutgoingMail(input.To, input.Cc, input.Subject); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_MAIL_ADDRESS", err.Error())
		return
	}
	var id uuid.UUID
	err := a.DB.QueryRow(r.Context(), `INSERT INTO mail_drafts(user_id,case_id,to_addresses,cc_addresses,subject,body) VALUES($1,$2,$3,$4,$5,$6) RETURNING id`, user.ID, input.CaseID, mustJSON(input.To), mustJSON(input.Cc), input.Subject, input.Body).Scan(&id)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "create", "mail_draft", &id, nil)
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "status": "draft"})
}

func (a *API) updateMailDraft(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "draftID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid draft id")
		return
	}
	user, _ := currentUser(r.Context())
	var existingCaseID *uuid.UUID
	if err := a.DB.QueryRow(r.Context(), `SELECT case_id FROM mail_drafts WHERE id=$1 AND user_id=$2 AND status='draft'`, id, user.ID).Scan(&existingCaseID); err != nil {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "draft not found")
		return
	}
	if existingCaseID != nil && !a.caseAccessForOwnerOrCollaborator(r, user.ID, *existingCaseID) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "draft not found")
		return
	}
	var input mailDraftInput
	if err := decodeJSON(r, &input); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "invalid mail draft")
		return
	}
	if input.CaseID != nil && !a.caseAccessForOwnerOrCollaborator(r, user.ID, *input.CaseID) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "case not found")
		return
	}
	if err := validateOutgoingMail(input.To, input.Cc, input.Subject); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_MAIL_ADDRESS", err.Error())
		return
	}
	res, err := a.DB.Exec(r.Context(), `UPDATE mail_drafts SET case_id=COALESCE($1,case_id),to_addresses=COALESCE($2,to_addresses),cc_addresses=COALESCE($3,cc_addresses),subject=COALESCE(NULLIF($4,''),subject),body=COALESCE(NULLIF($5,''),body),updated_at=now() WHERE id=$6 AND user_id=$7 AND status='draft'`, input.CaseID, nullableJSONSlice(input.To), nullableJSONSlice(input.Cc), input.Subject, input.Body, id, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if res.RowsAffected() == 0 {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "draft not found")
		return
	}
	a.audit(r.Context(), &user.ID, "update", "mail_draft", &id, nil)
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "status": "draft"})
}

func (a *API) attachMailDraft(w http.ResponseWriter, r *http.Request) {
	draftID, err := uuid.Parse(chi.URLParam(r, "draftID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid draft id")
		return
	}
	user, _ := currentUser(r.Context())
	var input struct {
		DocumentVersionID uuid.UUID `json:"documentVersionId"`
	}
	if err := decodeJSON(r, &input); err != nil || input.DocumentVersionID == uuid.Nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "documentVersionId is required")
		return
	}
	var docID, caseID uuid.UUID
	var ownerID uuid.UUID
	var visibility string
	var downloadAllowed bool
	var scanStatus string
	err = a.DB.QueryRow(r.Context(), `SELECT d.id,d.case_id,d.owner_id,d.visibility,d.download_allowed,v.scan_status FROM document_versions v JOIN documents d ON d.id=v.document_id WHERE v.id=$1 AND d.deleted_at IS NULL`, input.DocumentVersionID).Scan(&docID, &caseID, &ownerID, &visibility, &downloadAllowed, &scanStatus)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "document version not found")
		return
	}
	if scanStatus != "passed" {
		writeError(w, r, http.StatusConflict, "DOCUMENT_SCAN_REQUIRED", "document scan has not passed")
		return
	}
	canUse, useErr := a.canUseDocument(r.Context(), user.ID, caseID, ownerID, visibility, downloadAllowed)
	if useErr != nil {
		writeServerError(w, r, useErr)
		return
	}
	if !canUse || !a.caseAccessForOwnerOrCollaborator(r, user.ID, caseID) {
		writeError(w, r, http.StatusForbidden, "ACTION_FORBIDDEN", "document cannot be attached")
		return
	}
	if !a.caseAccessForOwnerOrCollaborator(r, user.ID, caseID) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "document version not found")
		return
	}
	// Serialize additions with other attachments and the transition to sending.
	tx, err := a.DB.Begin(r.Context())
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	var draftCase *uuid.UUID
	err = tx.QueryRow(r.Context(), `SELECT case_id FROM mail_drafts WHERE id=$1 AND user_id=$2 AND status='draft' FOR UPDATE`, draftID, user.ID).Scan(&draftCase)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "draft not found")
		return
	}
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if draftCase != nil && *draftCase != caseID {
		writeError(w, r, http.StatusBadRequest, "CASE_MISMATCH", "attachment does not belong to draft case")
		return
	}
	_, err = tx.Exec(r.Context(), `INSERT INTO mail_draft_attachments(draft_id,document_version_id) VALUES($1,$2) ON CONFLICT DO NOTHING`, draftID, input.DocumentVersionID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	// Sum after ON CONFLICT so attaching the same version twice counts once.
	var total int64
	err = tx.QueryRow(r.Context(), `SELECT COALESCE(SUM(v.byte_size),0)::bigint
 FROM mail_draft_attachments da JOIN document_versions v ON v.id=da.document_version_id WHERE da.draft_id=$1`, draftID).Scan(&total)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	lim := a.mailLimits()
	if total > lim.attachments {
		lim.writeError(w, r, errMailAttachmentsTooLarge)
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeServerError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"draftId": draftID, "documentVersionId": input.DocumentVersionID, "attachmentBytes": total, "attachmentLimitBytes": lim.attachments, "messageLimitBytes": lim.message})
}

func (a *API) sendMailDraft(w http.ResponseWriter, r *http.Request) {
	draftID, err := uuid.Parse(chi.URLParam(r, "draftID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid draft id")
		return
	}
	user, _ := currentUser(r.Context())
	var input struct {
		Confirmed bool `json:"confirmed"`
	}
	if err := decodeJSON(r, &input); err != nil || !input.Confirmed {
		writeError(w, r, http.StatusBadRequest, "MAIL_CONFIRMATION_REQUIRED", "sending email requires confirmed=true")
		return
	}
	email, _, smtpAddr, code, err := a.mailCredentials(r)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "MAIL_NOT_CONFIGURED", "mail profile is not configured")
		return
	}
	var to, cc []byte
	var draftCase *uuid.UUID
	var subject, body string
	sendingToken := uuid.New()
	err = a.DB.QueryRow(r.Context(), `UPDATE mail_drafts SET status='sending',sending_started_at=now(),sending_token=$3,updated_at=now() WHERE id=$1 AND user_id=$2 AND status='draft' RETURNING case_id,to_addresses,cc_addresses,subject,body`, draftID, user.ID, sendingToken).Scan(&draftCase, &to, &cc, &subject, &body)
	if err != nil {
		writeError(w, r, http.StatusConflict, "DRAFT_ALREADY_SENDING", "draft is already being sent or is no longer editable")
		return
	}
	if draftCase != nil && !a.caseAccessForOwnerOrCollaborator(r, user.ID, *draftCase) {
		_, _ = a.DB.Exec(r.Context(), `UPDATE mail_drafts SET status='draft',sending_started_at=NULL,sending_token=NULL WHERE id=$1 AND user_id=$2 AND sending_token=$3`, draftID, user.ID, sendingToken)
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "draft not found")
		return
	}
	var recipients, ccRecipients []string
	_ = json.Unmarshal(to, &recipients)
	_ = json.Unmarshal(cc, &ccRecipients)
	if len(recipients) == 0 || subject == "" {
		_, _ = a.DB.Exec(r.Context(), `UPDATE mail_drafts SET status='draft',sending_started_at=NULL,sending_token=NULL WHERE id=$1 AND user_id=$2 AND sending_token=$3`, draftID, user.ID, sendingToken)
		writeError(w, r, http.StatusBadRequest, "INVALID_DRAFT", "draft needs recipients and subject")
		return
	}
	if err := validateOutgoingMail(recipients, ccRecipients, subject); err != nil {
		_, _ = a.DB.Exec(r.Context(), `UPDATE mail_drafts SET status='draft',sending_started_at=NULL,sending_token=NULL WHERE id=$1 AND user_id=$2 AND sending_token=$3`, draftID, user.ID, sendingToken)
		writeError(w, r, http.StatusBadRequest, "INVALID_MAIL_ADDRESS", err.Error())
		return
	}
	attachments, err := a.draftAttachments(r, draftID, user.ID)
	if err != nil {
		_, _ = a.DB.Exec(r.Context(), `UPDATE mail_drafts SET status='draft',sending_started_at=NULL,sending_token=NULL WHERE id=$1 AND user_id=$2 AND sending_token=$3`, draftID, user.ID, sendingToken)
		if strings.Contains(err.Error(), "document scan has not passed") {
			writeError(w, r, http.StatusConflict, "DOCUMENT_SCAN_REQUIRED", err.Error())
			return
		}
		writeServerError(w, r, err)
		return
	}
	lim := a.mailLimits()
	raw, err := lim.buildMailMIME(email, recipients, ccRecipients, subject, body, attachments)
	if err != nil {
		_, _ = a.DB.Exec(r.Context(), `UPDATE mail_drafts SET status='draft',sending_started_at=NULL,sending_token=NULL WHERE id=$1 AND user_id=$2 AND sending_token=$3`, draftID, user.ID, sendingToken)
		if !lim.writeError(w, r, err) {
			writeServerError(w, r, err)
		}
		return
	}
	if err := deliverSMTP(email, smtpAddr, code, append(append([]string{}, recipients...), ccRecipients...), raw); err != nil {
		_, _ = a.DB.Exec(r.Context(), `UPDATE mail_drafts SET status='draft',sending_started_at=NULL,sending_token=NULL WHERE id=$1 AND user_id=$2 AND sending_token=$3`, draftID, user.ID, sendingToken)
		writeDeliveryError(w, r, err)
		return
	}
	_, err = a.DB.Exec(r.Context(), `UPDATE mail_drafts SET status='sent',sending_started_at=NULL,sending_token=NULL,updated_at=now() WHERE id=$1 AND user_id=$2 AND sending_token=$3`, draftID, user.ID, sendingToken)
	if err != nil {
		_, _ = a.DB.Exec(r.Context(), `UPDATE mail_drafts SET status='sent_unknown',sending_started_at=NULL,updated_at=now() WHERE id=$1 AND user_id=$2 AND sending_token=$3`, draftID, user.ID, sendingToken)
		writeError(w, r, http.StatusAccepted, "MAIL_SENT_STATUS_UNKNOWN", "mail was submitted but draft status could not be persisted")
		return
	}
	a.audit(r.Context(), &user.ID, "send", "mail_draft", &draftID, map[string]any{"recipient_count": len(recipients) + len(ccRecipients)})
	writeJSON(w, http.StatusAccepted, map[string]any{"id": draftID, "status": "sent"})
}

func (a *API) resolveMailDraftSent(w http.ResponseWriter, r *http.Request) {
	draftID, err := uuid.Parse(chi.URLParam(r, "draftID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid draft id")
		return
	}
	var input struct {
		Confirmed bool `json:"confirmed"`
	}
	if err := decodeJSON(r, &input); err != nil || !input.Confirmed {
		writeError(w, r, http.StatusBadRequest, "CONFIRMATION_REQUIRED", "confirm that the email was submitted before resolving status")
		return
	}
	user, _ := currentUser(r.Context())
	result, err := a.DB.Exec(r.Context(), `UPDATE mail_drafts SET status='sent',sending_started_at=NULL,sending_token=NULL,updated_at=now() WHERE id=$1 AND user_id=$2 AND status='sent_unknown'`, draftID, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if result.RowsAffected() == 0 {
		writeError(w, r, http.StatusConflict, "DRAFT_NOT_SENT_UNKNOWN", "draft does not need send-status resolution")
		return
	}
	a.audit(r.Context(), &user.ID, "resolve_sent", "mail_draft", &draftID, nil)
	writeJSON(w, http.StatusOK, map[string]any{"id": draftID, "status": "sent"})
}

type mailAttachment struct {
	Filename    string
	ContentType string
	Path        string
}

func (a *API) draftAttachments(r *http.Request, draftID, userID uuid.UUID) ([]mailAttachment, error) {
	rows, err := a.DB.Query(r.Context(), `SELECT v.original_filename,v.content_type,v.storage_key,v.scan_status,d.case_id,d.owner_id,d.visibility,d.download_allowed FROM mail_draft_attachments da JOIN document_versions v ON v.id=da.document_version_id JOIN documents d ON d.id=v.document_id JOIN cases c ON c.id=d.case_id AND c.deleted_at IS NULL JOIN mail_drafts md ON md.id=da.draft_id WHERE da.draft_id=$1 AND md.user_id=$2 AND d.deleted_at IS NULL`, draftID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]mailAttachment, 0)
	for rows.Next() {
		var name, typ, key, scanStatus string
		var caseID uuid.UUID
		var ownerID uuid.UUID
		var visibility string
		var downloadAllowed bool
		if err := rows.Scan(&name, &typ, &key, &scanStatus, &caseID, &ownerID, &visibility, &downloadAllowed); err != nil {
			return nil, err
		}
		canUse, useErr := a.canUseDocument(r.Context(), userID, caseID, ownerID, visibility, downloadAllowed)
		if useErr != nil {
			return nil, useErr
		}
		if !a.caseAccessForOwnerOrCollaborator(r, userID, caseID) || !canUse {
			return nil, fmt.Errorf("document is no longer available for this draft")
		}
		if scanStatus != "passed" {
			return nil, fmt.Errorf("document scan has not passed")
		}
		path, err := safeExistingStoragePath(a.Config.FileStorageDir, key)
		if err != nil {
			return nil, err
		}
		items = append(items, mailAttachment{safeFilename(name), typ, path})
	}
	return items, rows.Err()
}
func nullableJSONSlice(value []string) any {
	if value == nil {
		return nil
	}
	return mustJSON(value)
}

func deliverSMTP(from, address, password string, recipients []string, raw []byte) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 8 * time.Second}, "tcp", address, &tls.Config{ServerName: host})
	if err != nil {
		return errSMTPConnect
	}
	if err := conn.SetDeadline(time.Now().Add(60 * time.Second)); err != nil {
		_ = conn.Close()
		return errSMTPConnect
	}
	client, err := smtp.NewClient(conn, host)
	if err != nil {
		_ = conn.Close()
		return errSMTPConnect
	}
	defer client.Close()
	if err := client.Auth(smtp.PlainAuth("", from, password, host)); err != nil {
		return errSMTPAuth
	}
	if ok, size := client.Extension("SIZE"); ok && smtpLimitExceeded(size, len(raw)) {
		return errSMTPSize
	}
	if err := client.Mail(from); err != nil {
		return err
	}
	for _, recipient := range recipients {
		if err := client.Rcpt(recipient); err != nil {
			return err
		}
	}
	writer, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := writer.Write(raw); err != nil {
		// Do not finalize a partially written DATA body. The deferred client close aborts it.
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	// DATA has already been accepted. A failed QUIT must not invite a duplicate send.
	_ = client.Quit()
	return nil
}
