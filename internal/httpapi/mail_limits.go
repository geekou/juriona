package httpapi

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/textproto"
	"os"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"juriona/internal/config"
)

type mailLimits struct{ attachments, message int64 }

func (a *API) mailLimits() mailLimits {
	l := mailLimits{a.Config.MaxMailAttachmentBytes, a.Config.MaxMailMessageBytes}
	if l.attachments <= 0 {
		l.attachments = config.DefaultMailAttachmentBytes
	}
	if l.message <= 0 {
		l.message = config.DefaultMailMessageBytes
	}
	return l
}

var (
	errMailAttachmentsTooLarge = errors.New("total attachment size exceeds limit")
	errMailMessageTooLarge     = errors.New("encoded message exceeds limit")
	errSMTPSize                = errors.New("mail provider message size limit exceeded")
)

func (l mailLimits) writeError(w http.ResponseWriter, r *http.Request, err error) bool {
	switch {
	case errors.Is(err, errMailAttachmentsTooLarge):
		writeError(w, r, http.StatusRequestEntityTooLarge, "MAIL_ATTACHMENTS_TOO_LARGE", fmt.Sprintf("combined attachments exceed %d bytes; reduce the attachments", l.attachments))
	case errors.Is(err, errMailMessageTooLarge):
		writeError(w, r, http.StatusRequestEntityTooLarge, "MAIL_MESSAGE_TOO_LARGE", fmt.Sprintf("encoded email exceeds %d bytes; shorten the body or reduce attachments", l.message))
	default:
		return false
	}
	return true
}

// RFC 1870: zero or a missing numeric SIZE advertises no fixed maximum.
func smtpLimitExceeded(value string, n int) bool {
	limit, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64)
	return err == nil && limit > 0 && uint64(n) > limit
}
func smtpSizeError(err error) bool {
	if errors.Is(err, errSMTPSize) {
		return true
	}
	var reply *textproto.Error
	if !errors.As(err, &reply) || reply.Code < 400 {
		return false
	}
	msg := strings.ToLower(strings.TrimSpace(reply.Msg))
	// 552 alone can also indicate an exhausted mailbox quota.
	for _, prefix := range []string{"5.3.4", "5.2.3", "4.3.4", "4.2.3"} {
		if msg == prefix || strings.HasPrefix(msg, prefix+" ") {
			return true
		}
	}
	for _, phrase := range []string{"message size exceeds", "message exceeds maximum", "message exceeds fixed maximum", "message too big", "mail is too large", "message size too large", "message size is too large", "message size larger than", "message too large", "message is too large", "message size limit exceeded", "maximum message size exceeded", "mail size exceeds", "mail too large", "邮件过大", "邮件大小超"} {
		if strings.Contains(msg, phrase) {
			return true
		}
	}
	return false
}

var (
	errSMTPConnect = errors.New("SMTP connection unavailable")
	errSMTPAuth    = errors.New("SMTP authorization failed")
)

func writeDeliveryError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, errSMTPConnect):
		writeError(w, r, http.StatusBadGateway, "MAIL_SMTP_UNAVAILABLE", "failed to connect to SMTP")
		return
	case errors.Is(err, errSMTPAuth):
		writeError(w, r, http.StatusBadGateway, "MAIL_AUTH_FAILED", "mail authorization failed")
		return
	}

	if smtpSizeError(err) {
		writeError(w, r, http.StatusRequestEntityTooLarge, "MAIL_PROVIDER_SIZE_LIMIT", "mail server size limit exceeded; reduce message or attachments")
		return
	}
	writeError(w, r, http.StatusBadGateway, "MAIL_SEND_FAILED", "SMTP delivery failed")
}

func mailCRLF(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\n", "\r\n")
}

// Bound the encoded buffer while composing. A 57-byte input block produces
// one line of at most 76 Base64 characters followed by CRLF (RFC 2045).
func (l mailLimits) buildMailMIME(from string, to, cc []string, subject, body string, attachments []mailAttachment) ([]byte, error) {
	remaining := l.attachments
	for _, att := range attachments {
		info, err := os.Stat(att.Path)
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("invalid attachment file")
		}
		if info.Size() > remaining {
			return nil, errMailAttachmentsTooLarge
		}
		remaining -= info.Size()
	}
	var buf bytes.Buffer
	boundary := "juriona-" + uuid.NewString()
	header := "From: " + from + "\r\nTo: " + strings.Join(to, ", ") + "\r\n"
	if len(cc) > 0 {
		header += "Cc: " + strings.Join(cc, ", ") + "\r\n"
	}
	header += "Subject: " + mime.QEncoding.Encode("UTF-8", subject) + "\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=\"" + boundary + "\"\r\n\r\n--" + boundary + "\r\nContent-Type: text/plain; charset=UTF-8\r\n\r\n"
	remaining = l.attachments
	write := func(s string) error {
		if int64(len(s)) > l.message-int64(buf.Len()) {
			return errMailMessageTooLarge
		}
		buf.WriteString(s)
		return nil
	}
	if err := write(header); err != nil {
		return nil, err
	}
	if err := write(mailCRLF(body) + "\r\n"); err != nil {
		return nil, err
	}
	for _, att := range attachments {
		filename := safeFilename(att.Filename)
		part := "--" + boundary + "\r\nContent-Type: " + mime.FormatMediaType(att.ContentType, map[string]string{"name": filename}) + "\r\nContent-Disposition: " + mime.FormatMediaType("attachment", map[string]string{"filename": filename}) + "\r\nContent-Transfer-Encoding: base64\r\n\r\n"
		if err := write(part); err != nil {
			return nil, err
		}
		if err := l.encodeAttachment(&buf, att.Path, &remaining); err != nil {
			return nil, err
		}
	}
	if err := write("--" + boundary + "--\r\n"); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
func (l mailLimits) encodeAttachment(buf *bytes.Buffer, path string, remaining *int64) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	r := bufio.NewReader(f)
	var block [57]byte
	var line [76]byte
	for {
		n, err := io.ReadFull(r, block[:])
		if err == io.EOF {
			return nil
		}
		if err != nil && err != io.ErrUnexpectedEOF {
			return err
		}
		if int64(n) > *remaining {
			return errMailAttachmentsTooLarge
		}
		*remaining -= int64(n)
		size := base64.StdEncoding.EncodedLen(n)
		if int64(size+2) > l.message-int64(buf.Len()) {
			return errMailMessageTooLarge
		}
		base64.StdEncoding.Encode(line[:], block[:n])
		buf.Write(line[:size])
		buf.WriteString("\r\n")
		if err == io.ErrUnexpectedEOF {
			return nil
		}
	}
}
