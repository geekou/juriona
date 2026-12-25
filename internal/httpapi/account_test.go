package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"mime/multipart"
	"net/http/httptest"
	"strings"
	"testing"

	"juriona/internal/security"
)

func avatarSample(t *testing.T, format string, width int) []byte {
	t.Helper()
	var b bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, width, 2))
	var err error
	if format == "png" {
		err = png.Encode(&b, img)
	} else {
		err = jpeg.Encode(&b, img, nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestAvatarValidation(t *testing.T) {
	valid := avatarSample(t, "png", 2)
	for _, data := range [][]byte{[]byte("not an image"), valid[:len(valid)/2]} {
		if _, err := normalizeAvatar(data); !errors.Is(err, errAvatarFormat) {
			t.Fatal(err)
		}
	}
	for _, data := range [][]byte{avatarSample(t, "png", 2049), make([]byte, maxAvatarBytes+1)} {
		if _, err := normalizeAvatar(data); !errors.Is(err, errAvatarSize) {
			t.Fatal(err)
		}
	}
	if data, err := normalizeAvatar(append(valid, []byte("trailing sensitive text")...)); err != nil || bytes.Contains(data, []byte("sensitive")) {
		t.Fatal("failed to strip trailing data")
	}
}

func accountRequest(t *testing.T, a *API, token, method, path, body string, want int) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	a.Routes().ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("%s %s got %d, want %d", method, path, w.Code, want)
	}
	return w
}

func TestAccountCredentials(t *testing.T) {
	a := testAPI(t)
	u := testUser(t, a, "lawyer")
	other := testUser(t, a, "lawyer")
	hash, ok := security.HashPassword("current-pass")
	if !ok {
		t.Fatal("hash")
	}
	if _, err := a.DB.Exec(context.Background(), `UPDATE users SET password_hash=$1 WHERE id=$2`, hash, u.ID); err != nil {
		t.Fatal(err)
	}
	login := func(email, pass string, status int) tokenResponse {
		w := accountRequest(t, a, "", "POST", "/auth/login", `{"email":"`+email+`","password":"`+pass+`"}`, status)
		var auth tokenResponse
		if status == 200 {
			if err := json.Unmarshal(w.Body.Bytes(), &auth); err != nil {
				t.Fatal(err)
			}
			if auth.User.ID != u.ID {
				t.Fatal("wrong account")
			}
		}
		return auth
	}
	revoked := func(auth tokenResponse) {
		accountRequest(t, a, auth.AccessToken, "GET", "/me", "", 401)
		accountRequest(t, a, "", "POST", "/auth/refresh", `{"refreshToken":"`+auth.RefreshToken+`"}`, 401)
	}
	first := login(u.Email, "current-pass", 200)
	second := login(u.Email, "current-pass", 200)
	email := func(address, pass string, status int) {
		accountRequest(t, a, first.AccessToken, "PUT", "/me/email", `{"email":"`+address+`","currentPassword":"`+pass+`"}`, status)
	}
	email("not an address", "current-pass", 400)
	email(strings.ToUpper(other.Email), "current-pass", 409)
	email("changed@example.org", "wrong", 403)
	email(" changed@example.org ", "current-pass", 204)
	revoked(first)
	revoked(second)
	login(u.Email, "current-pass", 401)
	auth := login("changed@example.org", "current-pass", 200)
	change := func(current, next string, status int) {
		accountRequest(t, a, auth.AccessToken, "PUT", "/me/password", `{"currentPassword":"`+current+`","newPassword":"`+next+`"}`, status)
	}
	change("wrong", "new-secret123", 403)
	change("current-pass", "short", 400)
	change("current-pass", "current-pass", 400)
	change("current-pass", "new-secret123", 204)
	revoked(auth)
	login("changed@example.org", "current-pass", 401)
	login("changed@example.org", "new-secret123", 200)
}

func TestPrivateAvatars(t *testing.T) {
	a := testAPI(t)
	u := testUser(t, a, "lawyer")
	other := testUser(t, a, "admin")
	auth, err := a.createSession(httptest.NewRequest("GET", "/", nil), u)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct{ method, path string }{{"PUT", "email"}, {"PUT", "password"}, {"PUT", "avatar"}, {"GET", "avatar"}, {"DELETE", "avatar"}} {
		accountRequest(t, a, "", x.method, "/me/"+x.path, "", 401)
	}
	upload := func(data []byte, status int) {
		var b bytes.Buffer
		form := multipart.NewWriter(&b)
		part, err := form.CreateFormFile("file", "avatar.png")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = part.Write(data); err != nil {
			t.Fatal(err)
		}
		if err = form.Close(); err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("PUT", "/api/v1/me/avatar", &b)
		r.Header.Set("Content-Type", form.FormDataContentType())
		r.Header.Set("Authorization", "Bearer "+auth.AccessToken)
		w := httptest.NewRecorder()
		a.Routes().ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("avatar upload %d %s", w.Code, w.Body.String())
		}
	}
	callAPI(t, a, u, "GET", "/me/avatar", "", 404)
	for _, format := range []string{"png", "jpeg"} {
		upload(avatarSample(t, format, 4), 204)
		upload([]byte("not an image"), 415)
		upload(make([]byte, maxAvatarBytes+1), 413)
		w := accountRequest(t, a, auth.AccessToken, "GET", "/me/avatar", "", 200)
		if w.Header().Get("Content-Type") != "image/"+format || !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
			t.Fatal(w.Header())
		}
		if _, got, err := image.Decode(w.Body); err != nil || got != format {
			t.Fatal(got, err)
		}
		if callAPI(t, a, u, "GET", "/me", "", 200)["hasAvatar"] != true {
			t.Fatal("missing avatar flag")
		}
		callAPI(t, a, other, "GET", "/me/avatar", "", 404)
	}
	fresh := accountRequest(t, a, "", "POST", "/auth/refresh", `{"refreshToken":"`+auth.RefreshToken+`"}`, 200)
	if err = json.Unmarshal(fresh.Body.Bytes(), &auth); err != nil || !auth.User.HasAvatar {
		t.Fatal("missing avatar on refresh")
	}
	callAPI(t, a, u, "DELETE", "/me/avatar", "", 204)
	callAPI(t, a, u, "GET", "/me/avatar", "", 404)
	if callAPI(t, a, u, "GET", "/me", "", 200)["hasAvatar"] != false {
		t.Fatal("avatar still present")
	}
}
