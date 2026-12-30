package httpapi

import (
	"errors"
	"net/http"
	"net/mail"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
)

type accountIdentifiers struct {
	Email    string `json:"email"`
	Phone    string `json:"phone"`
	Username string `json:"username"`
}

type credentialField string

const (
	emailIdentifier    credentialField = "email"
	phoneIdentifier    credentialField = "phone"
	usernameIdentifier credentialField = "username"
)

func normalizeEmail(value string) (string, bool) {
	value = strings.TrimSpace(value)
	addr, err := mail.ParseAddress(value)
	return value, err == nil && addr.Address == value && len(value) <= 254
}

var mainlandPhonePattern = regexp.MustCompile(`^1[3-9][0-9]{9}$`)
var internationalPhonePattern = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)

func normalizePhone(value string) (string, bool) {
	value = strings.TrimSpace(value)
	if mainlandPhonePattern.MatchString(value) {
		value = "+86" + value
	}
	if strings.HasPrefix(value, "+86") {
		return value, mainlandPhonePattern.MatchString(strings.TrimPrefix(value, "+86"))
	}
	return value, internationalPhonePattern.MatchString(value)
}

func normalizeUsername(value string) (string, bool) {
	value = strings.TrimSpace(value)
	length := utf8.RuneCountInString(value)
	if length < 2 || length > 32 {
		return value, false
	}
	hasLetter := false
	for _, r := range value {
		switch {
		case unicode.IsLetter(r):
			hasLetter = true
		case unicode.IsDigit(r) || unicode.IsMark(r) || r == '_' || r == '-':
		default:
			return value, false
		}
	}
	return value, hasLetter
}

func lookupIdentifier(identifier, email, phone, username string) (credentialField, string, bool) {
	value := strings.TrimSpace(identifier)
	email, phone, username = strings.TrimSpace(email), strings.TrimSpace(phone), strings.TrimSpace(username)
	count := 0
	for _, field := range []string{value, email, phone, username} {
		if field != "" {
			count++
		}
	}
	if count != 1 {
		return "", "", false
	}
	switch {
	case email != "":
		return emailIdentifier, email, true
	case phone != "":
		phone, ok := normalizePhone(phone)
		return phoneIdentifier, phone, ok
	case username != "":
		username, ok := normalizeUsername(username)
		return usernameIdentifier, username, ok
	case strings.Contains(value, "@"):
		return emailIdentifier, value, true
	case strings.HasPrefix(value, "+") || mainlandPhonePattern.MatchString(value):
		value, ok := normalizePhone(value)
		return phoneIdentifier, value, ok
	default:
		value, ok := normalizeUsername(value)
		return usernameIdentifier, value, ok
	}
}

// predicate uses a fixed table alias and placeholder in all account lookups.
func (kind credentialField) predicate() string {
	switch kind {
	case emailIdentifier:
		return "lower(u.email)=lower($1)"
	case phoneIdentifier:
		return "u.phone=$1"
	case usernameIdentifier:
		return "lower(u.username)=lower($1)"
	default:
		panic("unknown account identifier")
	}
}

func writeIdentifierConflict(w http.ResponseWriter, r *http.Request, err error) bool {
	var dbErr *pgconn.PgError
	if !errors.As(err, &dbErr) || dbErr.Code != "23505" {
		return false
	}
	switch dbErr.ConstraintName {
	case "users_email_lower_idx":
		writeError(w, r, http.StatusConflict, "EMAIL_ALREADY_EXISTS", "email is already registered")
	case "users_phone_idx":
		writeError(w, r, http.StatusConflict, "PHONE_ALREADY_EXISTS", "phone is already registered")
	case "users_username_lower_idx":
		writeError(w, r, http.StatusConflict, "USERNAME_ALREADY_EXISTS", "username is already registered")
	default:
		return false
	}
	return true
}
