package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"juriona/internal/security"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

func TestIdentifierLookup(t *testing.T) {
	for _, tc := range []struct {
		in    string
		kind  credentialField
		value string
	}{
		{"  lawyer@example.org ", emailIdentifier, "lawyer@example.org"},
		{"13800138000", phoneIdentifier, "+8613800138000"},
		{"+8613800138000", phoneIdentifier, "+8613800138000"},
		{"+14155550123", phoneIdentifier, "+14155550123"},
		{" 律师_01 ", usernameIdentifier, "律师_01"},
	} {
		kind, value, ok := lookupIdentifier(tc.in, "", "", "")
		if !ok || kind != tc.kind || value != tc.value {
			t.Fatalf("%q resolved to %q, %q, %t", tc.in, kind, value, ok)
		}
	}
	for _, input := range []string{"", "+86", "12345", "+01234567", "name space", strings.Repeat("a", 33)} {
		if _, _, ok := lookupIdentifier(input, "", "", ""); ok {
			t.Errorf("unexpected identifier %q", input)
		}
	}
}

func TestInvitationAndAccountIdentifiers(t *testing.T) {
	a := testAPI(t)
	emailCode := configureTestSpug(a)
	admin := testUser(t, a, "admin")
	other := testUser(t, a, "lawyer")
	const password = "current-pass"
	invite := func(body string) string {
		t.Helper()
		data := callAPI(t, a, admin, "POST", "/admin/invitations", body, 201)
		if _, exists := data["email"]; exists || data["expiresAt"] == nil || data["token"] == "" {
			t.Fatal("invalid invitation response")
		}
		return data["token"].(string)
	}
	register := func(token, fields string, status int) tokenResponse {
		t.Helper()
		body := fmt.Sprintf(`{"invitationToken":%q,"displayName":"律师","password":%q,%s}`, token, password, fields)
		var input map[string]any
		if err := json.Unmarshal([]byte(body), &input); err != nil {
			t.Fatal(err)
		}
		if email, ok := input["email"].(string); ok && email != "" {
			input["emailVerificationCode"] = emailCode(t, token, email)
			encoded, err := json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			body = string(encoded)
		}
		w := accountRequest(t, a, "", "POST", "/auth/register", body, status)
		var response tokenResponse
		if status == 201 {
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || response.User.IsAdmin || response.AccessToken == "" {
				t.Fatal("invalid registration response", err)
			}
		}
		return response
	}
	login := func(field, value, pass string, status int) tokenResponse {
		t.Helper()
		body := fmt.Sprintf(`{%q:%q,"password":%q}`, field, value, pass)
		w := accountRequest(t, a, "", "POST", "/auth/login", body, status)
		var auth tokenResponse
		if status == 200 {
			if err := json.Unmarshal(w.Body.Bytes(), &auth); err != nil {
				t.Fatal(err)
			}
		}
		return auth
	}
	callAPI(t, a, other, "POST", "/admin/invitations", "", 403)
	callAPI(t, a, admin, "POST", "/admin/invitations", `{"email":"test@example.org"}`, 400)
	code := invite("")
	register(code, `"phone":"123"`, 400)
	register(code, `"email":"","username":"13800138000"`, 400)
	register(code, `"email":""`, 400)
	register(code, `"phone":"13800138000"`, 400)
	phone := register(code, `"email":"phone@example.org","phone":"13800138000"`, 201)
	if phone.User.Email != "phone@example.org" || phone.User.Phone != "+8613800138000" {
		t.Fatalf("unexpected account %v", phone.User)
	}
	register(code, `"email":"","username":"unused"`, 400)
	code = invite("{}")
	register(code, `"email":"dupe-phone@example.org","phone":"+8613800138000"`, 409)
	code = invite("{}")
	name := register(code, `"email":"name@example.org","username":"Legal_陈"`, 201)
	code = invite("{}")
	register(code, `"email":"duplicate-name@example.org","username":"legal_陈"`, 409)
	code = invite("{}")
	email := register(code, `"email":"test@example.org"`, 201)
	for _, test := range []struct {
		field, value string
		want         User
	}{
		{"identifier", "13800138000", phone.User},
		{"phone", "+8613800138000", phone.User},
		{"identifier", "legal_陈", name.User},
		{"username", "LEGAL_陈", name.User},
		{"identifier", "TEST@EXAMPLE.ORG", email.User},
		{"email", "test@example.org", email.User},
	} {
		got := login(test.field, test.value, password, 200)
		if got.User.ID != test.want.ID {
			t.Fatal("wrong login account")
		}
	}
	accountRequest(t, a, "", "POST", "/auth/login", `{"identifier":"legal_陈","phone":"13800138000","password":"current-pass"}`, 400)
	w := accountRequest(t, a, "", "POST", "/auth/refresh", `{"refreshToken":"`+phone.RefreshToken+`"}`, 200)
	if err := json.Unmarshal(w.Body.Bytes(), &phone); err != nil || phone.User.Phone != "+8613800138000" {
		t.Fatal("phone missing from refresh response")
	}
	me := callAPI(t, a, phone.User, "PATCH", "/me", `{"displayName":"新昵称"}`, 200)
	if me["displayName"] != "新昵称" || me["phone"] != phone.User.Phone || me["email"] != phone.User.Email {
		t.Fatalf("wrong profile %v", me)
	}
	users := callAPI(t, a, admin, "GET", "/admin/users", "", 200)["items"].([]any)
	if len(users) != 5 {
		t.Fatalf("wrong admin user count %d", len(users))
	}
	root := "/cases/" + callAPI(t, a, other, "POST", "/cases", `{"title":"协作"}`, 201)["id"].(string)
	callAPI(t, a, other, "POST", root+"/collaborators", `{"identifier":"13800138000"}`, 201)
	callAPI(t, a, other, "POST", root+"/collaborators", `{"identifier":"Legal_陈"}`, 201)
	collaborators := callAPI(t, a, other, "GET", root+"/collaborators", "", 200)["items"].([]any)
	if len(collaborators) != 2 {
		t.Fatal("missing collaborators")
	}
	for _, item := range collaborators {
		if _, exists := item.(map[string]any)["phone"]; exists {
			t.Fatal("phone leaked to collaborator")
		}
	}

	change := func(auth tokenResponse, field, value, current string, status int) {
		t.Helper()
		body := fmt.Sprintf(`{%q:%q,"currentPassword":%q}`, field, value, current)
		accountRequest(t, a, auth.AccessToken, "PUT", "/me/"+field, body, status)
		if status == 204 {
			accountRequest(t, a, auth.AccessToken, "GET", "/me", "", 401)
			accountRequest(t, a, "", "POST", "/auth/refresh", `{"refreshToken":"`+auth.RefreshToken+`"}`, 401)
		}
	}
	change(phone, "username", "legal_陈", password, 409)
	change(phone, "username", "new_user", "bad", 403)
	change(phone, "username", "new_user", password, 204)
	phone = login("identifier", "new_user", password, 200)
	change(phone, "phone", "13800138000", password, 400)
	change(phone, "phone", "13900139000", password, 204)
	login("identifier", "13800138000", password, 401)
	phone = login("phone", "13900139000", password, 200)
	change(phone, "username", "renamed", password, 204)
	login("identifier", "new_user", password, 401)
	phone = login("identifier", "renamed", password, 200)
	accountRequest(t, a, phone.AccessToken, "PUT", "/me/password", `{"currentPassword":"current-pass","newPassword":"updated-pass"}`, 204)
	phone = login("identifier", "13900139000", "updated-pass", 200)
	if phone.User.Username != "renamed" || phone.User.Email != "phone@example.org" {
		t.Fatal("changing password corrupted account identifiers")
	}
	change(phone, "email", "another@example.org", "updated-pass", 204)
	if login("identifier", "another@example.org", "updated-pass", 200).User.ID != phone.User.ID {
		t.Fatal("linked email resolved to wrong account")
	}

}

func TestUpgradeAccountIdentifiers(t *testing.T) {
	a := testAPI(t)
	emailCode := configureTestSpug(a)
	ctx := context.Background()
	db := stdlib.OpenDBFromPool(a.DB)
	defer db.Close()
	const migrations = "../../db/migrations"
	if err := goose.DownTo(db, migrations, 24); err != nil {
		t.Fatal(err)
	}
	admin := testUser(t, a, "admin")
	hash, ok := security.HashPassword("old-password")
	if !ok {
		t.Fatal("could not hash test password")
	}
	if _, err := a.DB.Exec(ctx, `UPDATE users SET password_hash=$1 WHERE id=$2`, hash, admin.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.DB.Exec(ctx, `INSERT INTO invitations(email,token_hash,invited_by,expires_at)
 VALUES('legacy@example.org',$1,$2,now()+interval '1 hour')`, tokenHash("old-code"), admin.ID); err != nil {
		t.Fatal(err)
	}
	if err := goose.Up(db, migrations); err != nil {
		t.Fatal(err)
	}
	accountRequest(t, a, "", "POST", "/auth/login", `{"email":"`+admin.Email+`","password":"old-password"}`, 200)
	accountRequest(t, a, "", "POST", "/auth/register", `{"invitationToken":"old-code","displayName":"律师","username":"other_user","password":"current-pass"}`, 400)
	code := emailCode(t, "old-code", "LEGACY@example.org")
	body := fmt.Sprintf(`{"invitationToken":"old-code","displayName":"律师","email":"LEGACY@example.org","phone":"+14155550123","username":"legacy_user","password":"current-pass","emailVerificationCode":%q}`, code)
	accountRequest(t, a, "", "POST", "/auth/register", body, 201)
}

func TestSignupEmailVerification(t *testing.T) {
	a := testAPI(t)
	if response := verificationRequest(t, a, "POST", "/auth/email-verifications", `{"invitationToken":"bad","email":"verify@example.org"}`, 503); response["code"] != "EMAIL_VERIFICATION_UNAVAILABLE" {
		t.Fatalf("expected missing Spug configuration error: %v", response)
	}
	emailCode := configureTestSpug(a)
	admin := testUser(t, a, "admin")
	invitation := callAPI(t, a, admin, "POST", "/admin/invitations", "", 201)["token"].(string)
	request := fmt.Sprintf(`{"invitationToken":%q,"email":"verify@example.org"}`, invitation)
	response := verificationRequest(t, a, "POST", "/auth/email-verifications", request, 202)
	if response["requestId"] != "test-request" || response["expiresAt"] == nil || response["resendAfter"] == nil {
		t.Fatalf("unexpected verification response: %v", response)
	}
	verificationRequest(t, a, "POST", "/auth/email-verifications", request, 429)
	verificationRequest(t, a, "POST", "/auth/email-verifications", fmt.Sprintf(`{"invitationToken":%q,"email":"another@example.org"}`, invitation), 429)

	otherInvitation := callAPI(t, a, admin, "POST", "/admin/invitations", "", 201)["token"].(string)
	code := emailCode(t, otherInvitation, "other@example.org")
	wrong := "000000"
	if code == wrong {
		wrong = "000001"
	}
	if wrong == code {
		wrong = "000002"
	}
	invalid := fmt.Sprintf(`{"invitationToken":%q,"email":"other@example.org","emailVerificationCode":%q,"displayName":"验证测试","password":"current-pass"}`, otherInvitation, wrong)
	accountRequest(t, a, "", "POST", "/auth/register", invalid, 400)
	valid := fmt.Sprintf(`{"invitationToken":%q,"email":"other@example.org","emailVerificationCode":%q,"displayName":"验证测试","password":"current-pass"}`, otherInvitation, code)
	accountRequest(t, a, "", "POST", "/auth/register", valid, 201)
	accountRequest(t, a, "", "POST", "/auth/login", `{"email":"other@example.org","password":"current-pass"}`, 200)

	limitedInvitation := callAPI(t, a, admin, "POST", "/admin/invitations", "", 201)["token"].(string)
	limitedCode := emailCode(t, limitedInvitation, "limited@example.org")
	wrong = "000000"
	if limitedCode == wrong {
		wrong = "000001"
	}
	if wrong == limitedCode {
		wrong = "000002"
	}
	for range signupCodeMaxTries {
		invalid = fmt.Sprintf(`{"invitationToken":%q,"email":"limited@example.org","emailVerificationCode":%q,"displayName":"验证测试","password":"current-pass"}`, limitedInvitation, wrong)
		accountRequest(t, a, "", "POST", "/auth/register", invalid, 400)
	}
	valid = fmt.Sprintf(`{"invitationToken":%q,"email":"limited@example.org","emailVerificationCode":%q,"displayName":"验证测试","password":"current-pass"}`, limitedInvitation, limitedCode)
	accountRequest(t, a, "", "POST", "/auth/register", valid, 400)
}

func TestPasswordResetByEmail(t *testing.T) {
	a := testAPI(t)
	emailCode := configureTestSpug(a)
	user := testUser(t, a, "lawyer")
	hash, ok := security.HashPassword("old-password")
	if !ok {
		t.Fatal("could not hash password")
	}
	if _, err := a.DB.Exec(context.Background(), `UPDATE users SET email='reset@example.org',password_hash=$1 WHERE id=$2`, hash, user.ID); err != nil {
		t.Fatal(err)
	}
	session, err := a.createSession(httptest.NewRequest("POST", "/", nil), user)
	if err != nil {
		t.Fatal(err)
	}
	verificationRequest(t, a, "POST", "/auth/password-resets", `{"email":"missing@example.org"}`, 202)
	code := emailCode(t, "", "reset@example.org")
	resetResponse := verificationRequest(t, a, "POST", "/auth/password-resets", `{"email":"reset@example.org"}`, 202)
	if resetResponse["status"] != "accepted" {
		t.Fatalf("password reset response exposed details: %v", resetResponse)
	}
	if session.AccessToken == "" {
		t.Fatal("missing test session")
	}
	wrong := "000000"
	if code == wrong {
		wrong = "000001"
	}
	if wrong == code {
		wrong = "000002"
	}
	verificationRequest(t, a, "POST", "/auth/password-resets/confirm", fmt.Sprintf(`{"email":"reset@example.org","emailVerificationCode":%q,"newPassword":"new-password"}`, wrong), 400)
	verificationRequest(t, a, "POST", "/auth/password-resets/confirm", fmt.Sprintf(`{"email":"reset@example.org","emailVerificationCode":%q,"newPassword":"new-password"}`, code), 200)
	verificationRequest(t, a, "POST", "/auth/password-resets/confirm", fmt.Sprintf(`{"email":"reset@example.org","emailVerificationCode":%q,"newPassword":"another-password"}`, code), 400)
	accountRequest(t, a, session.AccessToken, "GET", "/me", "", 401)
	accountRequest(t, a, "", "POST", "/auth/login", `{"email":"reset@example.org","password":"new-password"}`, 200)

	limitedUser := testUser(t, a, "lawyer")
	if _, err := a.DB.Exec(context.Background(), `UPDATE users SET email='reset-limit@example.org' WHERE id=$1`, limitedUser.ID); err != nil {
		t.Fatal(err)
	}
	limitedCode := emailCode(t, "", "reset-limit@example.org")
	wrong = "000000"
	if limitedCode == wrong {
		wrong = "000001"
	}
	if wrong == limitedCode {
		wrong = "000002"
	}
	for range signupCodeMaxTries {
		verificationRequest(t, a, "POST", "/auth/password-resets/confirm", fmt.Sprintf(`{"email":"reset-limit@example.org","emailVerificationCode":%q,"newPassword":"new-password"}`, wrong), 400)
	}
	verificationRequest(t, a, "POST", "/auth/password-resets/confirm", fmt.Sprintf(`{"email":"reset-limit@example.org","emailVerificationCode":%q,"newPassword":"new-password"}`, limitedCode), 400)
}

func configureTestSpug(a *API) func(*testing.T, string, string) string {
	a.Config.SpugMailTemplateCode = "test-template"
	lastCode := ""
	a.verificationTransport = verificationRoundTripper(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "push.spug.cc" || r.URL.Path != "/mail/test-template" {
			return nil, fmt.Errorf("unexpected Spug endpoint %s", r.URL.String())
		}
		var payload map[string]string
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload["to"] == "" || (payload["scene"] != "注册验证" && payload["scene"] != "密码重置") || len(payload["code"]) != 6 || payload["minute"] != "10" {
			return nil, fmt.Errorf("unexpected Spug verification payload")
		}
		lastCode = payload["code"]
		body := `{"code":200,"msg":"请求成功","request_id":"test-request"}`
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})
	return func(t *testing.T, invitation, email string) string {
		t.Helper()
		lastCode = ""
		if invitation == "" {
			verificationRequest(t, a, "POST", "/auth/password-resets", fmt.Sprintf(`{"email":%q}`, email), 202)
		} else {
			request := fmt.Sprintf(`{"invitationToken":%q,"email":%q}`, invitation, email)
			verificationRequest(t, a, "POST", "/auth/email-verifications", request, 202)
		}
		if lastCode == "" {
			t.Fatal("Spug mock did not observe verification code request")
		}
		return lastCode
	}
}

func verificationRequest(t *testing.T, a *API, method, path, body string, want int) map[string]any {
	t.Helper()
	r := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	a.Routes().ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("%s %s got %d, want %d: %s", method, path, w.Code, want, w.Body.String())
	}
	var value map[string]any
	if w.Body.Len() > 0 {
		if err := json.Unmarshal(w.Body.Bytes(), &value); err != nil {
			t.Fatal(err)
		}
	}
	return value
}
