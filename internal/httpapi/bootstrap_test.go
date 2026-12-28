package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"juriona/internal/db"
)

func TestInitialLawyer(t *testing.T) {
	a := testAPI(t)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "initial-lawyer.secret")
	const email = "initial@example.org"
	created := make(chan bool, 2)
	failures := make(chan error, 2)
	for range 2 {
		go func() {
			added, err := db.EnsureInitialLawyer(ctx, a.DB, email, path)
			created <- added
			failures <- err
		}()
	}
	count := 0
	for range 2 {
		if <-created {
			count++
		}
		if err := <-failures; err != nil {
			t.Fatal(err)
		}
	}
	if count != 1 {
		t.Fatalf("initial lawyer was created %d times", count)
	}
	credential, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("initial lawyer password file permissions: %v, %v", info, err)
	}
	request := func(endpoint string, body any) tokenResponse {
		t.Helper()
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		a.Routes().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/auth/"+endpoint, strings.NewReader(string(encoded))))
		if w.Code != http.StatusOK {
			t.Fatalf("%s returned %d: %s", endpoint, w.Code, w.Body.String())
		}
		var result tokenResponse
		if err := json.NewDecoder(w.Body).Decode(&result); err != nil {
			t.Fatal(err)
		}
		if result.User.Role != "lawyer" || !result.User.IsAdmin {
			t.Fatalf("wrong identity or permissions: %+v", result.User)
		}
		return result
	}
	login := request("login", loginRequest{Email: email, Password: strings.TrimSpace(string(credential))})
	request("refresh", map[string]string{"refreshToken": login.RefreshToken})
	manager := login.User
	owner := testUser(t, a, "lawyer")
	callAPI(t, a, manager, http.MethodGet, "/admin/users", "", 200)
	callAPI(t, a, owner, http.MethodGet, "/admin/users", "", 403)
	callAPI(t, a, manager, http.MethodPatch, "/admin/users/"+manager.ID.String()+"/status", `{"status":"disabled"}`, 409)
	caseID := callAPI(t, a, owner, http.MethodPost, "/cases", `{"title":"协作案件"}`, 201)["id"].(string)
	casePath := "/cases/" + caseID
	callAPI(t, a, manager, http.MethodGet, casePath, "", 404)
	callAPI(t, a, owner, http.MethodPost, casePath+"/collaborators", fmt.Sprintf(`{"email":%q}`, email), 201)
	callAPI(t, a, manager, http.MethodGet, casePath, "", 200)
	callAPI(t, a, manager, http.MethodPost, "/cases", `{"title":"本人案件"}`, 201)

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if added, err := db.EnsureInitialLawyer(ctx, a.DB, "different@example.org", path); added || err != nil {
		t.Fatalf("restart must not replace the account: created=%v, error=%v", added, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("restart regenerated the password file: %v", err)
	}
	request("login", loginRequest{Email: email, Password: strings.TrimSpace(string(credential))})
}
