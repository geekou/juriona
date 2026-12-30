package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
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
	register(code, `"username":"13800138000"`, 400)
	register(code, `"email":""`, 400)
	phone := register(code, `"phone":"13800138000"`, 201)
	if phone.User.Email != "" || phone.User.Phone != "+8613800138000" {
		t.Fatalf("unexpected account %v", phone.User)
	}
	register(code, `"username":"unused"`, 400)
	code = invite("{}")
	register(code, `"phone":"+8613800138000"`, 409)
	name := register(code, `"username":"Legal_陈"`, 201)
	code = invite("{}")
	register(code, `"username":"legal_陈"`, 409)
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
	if me["displayName"] != "新昵称" || me["phone"] != phone.User.Phone || me["email"] != nil {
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
	if phone.User.Username != "renamed" || phone.User.Email != "" {
		t.Fatal("changing password corrupted account identifiers")
	}
	change(phone, "email", "another@example.org", "updated-pass", 204)
	if login("identifier", "another@example.org", "updated-pass", 200).User.ID != phone.User.ID {
		t.Fatal("linked email resolved to wrong account")
	}

}

func TestUpgradeAccountIdentifiers(t *testing.T) {
	a := testAPI(t)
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
	accountRequest(t, a, "", "POST", "/auth/register", `{"invitationToken":"old-code","displayName":"律师","email":"LEGACY@example.org","phone":"+14155550123","username":"legacy_user","password":"current-pass"}`, 201)
}
