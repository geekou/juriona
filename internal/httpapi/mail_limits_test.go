package httpapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMailSizeLimits(t *testing.T) {
	d := t.TempDir()
	p := filepath.Join(d, "doc")
	if err := os.WriteFile(p, bytes.Repeat([]byte("a"), 58), 0600); err != nil {
		t.Fatal(err)
	}
	att := mailAttachment{"test.txt", "text/plain", p}
	build := func(total, encoded int64) ([]byte, error) {
		return (mailLimits{total, encoded}).buildMailMIME("a@example.org", []string{"b@example.org"}, nil, "测试", "a\nb", []mailAttachment{att, att})
	}
	if _, err := build(115, 10000); !errors.Is(err, errMailAttachmentsTooLarge) {
		t.Fatal(err)
	}
	raw, err := build(116, 10000)
	if err != nil || bytes.Count(raw, []byte("\r\nYQ==\r\n")) != 2 || !bytes.Contains(raw, []byte("a\r\nb")) {
		t.Fatal("base64 wrapping or CRLF", err)
	}
	n := int64(len(raw))
	if _, err := build(116, n); err != nil {
		t.Fatal(err)
	}
	if _, err := build(116, n-1); !errors.Is(err, errMailMessageTooLarge) {
		t.Fatal(err)
	}
	if smtpLimitExceeded("0", 10) || smtpLimitExceeded("", 10) || smtpLimitExceeded("10", 10) || !smtpLimitExceeded("9", 10) {
		t.Fatal("SMTP SIZE boundary")
	}
	for _, tc := range []struct {
		err    error
		code   string
		status int
	}{{errSMTPConnect, "MAIL_SMTP_UNAVAILABLE", 502}, {errSMTPAuth, "MAIL_AUTH_FAILED", 502}, {errSMTPSize, "MAIL_PROVIDER_SIZE_LIMIT", 413}, {&textproto.Error{Code: 552, Msg: "5.3.4 Message too big"}, "MAIL_PROVIDER_SIZE_LIMIT", 413}, {&textproto.Error{Code: 552, Msg: "Message size exceeds fixed maximum message size"}, "MAIL_PROVIDER_SIZE_LIMIT", 413}, {&textproto.Error{Code: 552, Msg: "5.2.2 Mailbox full"}, "MAIL_SEND_FAILED", 502}, {errors.New("timeout"), "MAIL_SEND_FAILED", 502}} {
		w := httptest.NewRecorder()
		writeDeliveryError(w, httptest.NewRequest("POST", "/", nil), tc.err)
		if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.code) {
			t.Fatal(w.Body.String())
		}
	}
}
func TestMailDraftSizeLimits(t *testing.T) {
	a := testAPI(t)
	u := testUser(t, a, "lawyer")
	ctx := context.Background()
	a.Config.MaxMailAttachmentBytes = 10
	a.Config.MaxMailMessageBytes = 16
	caseID := callAPI(t, a, u, "POST", "/cases", `{"title":"mail"}`, 201)["id"].(string)
	draft := callAPI(t, a, u, "POST", "/mail/drafts", `{"to":["b@example.org"],"subject":"test","body":"text"}`, 201)["id"].(string)
	var doc uuid.UUID
	if err := a.DB.QueryRow(ctx, `INSERT INTO documents(case_id,owner_id,title,visibility,download_allowed) VALUES($1,$2,'doc','private',true) RETURNING id`, caseID, u.ID).Scan(&doc); err != nil {
		t.Fatal(err)
	}
	path := "/mail/drafts/" + draft
	attach := func(index int, n int, status int) map[string]any {
		name := fmt.Sprintf("a%d.txt", index)
		if err := os.WriteFile(filepath.Join(a.Config.FileStorageDir, name), make([]byte, n), 0600); err != nil {
			t.Fatal(err)
		}
		var id uuid.UUID
		err := a.DB.QueryRow(ctx, `INSERT INTO document_versions(document_id,version_number,storage_key,original_filename,content_type,byte_size,sha256,uploaded_by,scan_status) VALUES($1,$2,$3,$3,'text/plain',$4,repeat('0',64),$5,'passed') ON CONFLICT(document_id,version_number) DO UPDATE SET original_filename=excluded.original_filename RETURNING id`, doc, index, name, n, u.ID).Scan(&id)
		if err != nil {
			t.Fatal(err)
		}
		return callAPI(t, a, u, "POST", path+"/attachments", `{"documentVersionId":"`+id.String()+`"}`, status)
	}
	attach(1, 6, 201)
	if attach(1, 6, 201)["attachmentBytes"] != float64(6) {
		t.Fatal("counted twice")
	}
	if attach(2, 5, 413)["code"] != "MAIL_ATTACHMENTS_TOO_LARGE" {
		t.Fatal("missing limit error")
	}
	if attach(3, 4, 201)["attachmentBytes"] != float64(10) {
		t.Fatal("addition not rolled back")
	}
	callAPI(t, a, u, "PUT", "/me/mail-profile", `{"provider":"163","email":"a@163.com","authorizationCode":"test-only"}`, 200)
	check := func(code string) {
		t.Helper()
		if result := callAPI(t, a, u, "POST", path+"/send", `{"confirmed":true}`, 413); result["code"] != code {
			t.Fatal(result)
		}
		var editable bool
		if err := a.DB.QueryRow(ctx, `SELECT status='draft' AND sending_token IS NULL AND sending_started_at IS NULL FROM mail_drafts WHERE id=$1`, draft).Scan(&editable); err != nil || !editable {
			t.Fatal("not editable", err)
		}
	}
	a.Config.MaxMailAttachmentBytes = 9
	check("MAIL_ATTACHMENTS_TOO_LARGE")
	a.Config.MaxMailAttachmentBytes = 10
	check("MAIL_MESSAGE_TOO_LARGE")
	if out := callAPI(t, a, u, "POST", "/mail/messages/send", `{"to":["b@example.org"],"subject":"test","body":"test","confirmed":true}`, 413); out["code"] != "MAIL_MESSAGE_TOO_LARGE" {
		t.Fatal(out)
	}
}
