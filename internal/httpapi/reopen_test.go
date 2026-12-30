package httpapi

import (
	"context"
	"testing"
)

func TestCaseReopen(t *testing.T) {
	a := testAPI(t)
	owner := testUser(t, a, "lawyer")
	collaborator := testUser(t, a, "lawyer")
	id := callAPI(t, a, owner, "POST", "/cases", `{"title":"重新办理","stage":"trial"}`, 201)["id"].(string)
	path := "/cases/" + id
	callAPI(t, a, owner, "POST", path+"/collaborators", `{"email":"`+collaborator.Email+`"}`, 201)
	callAPI(t, a, owner, "POST", path+"/reopen", "", 409)
	callAPI(t, a, owner, "POST", path+"/close", "", 200)
	closed := callAPI(t, a, owner, "GET", path, "", 200)
	if closed["closedAt"] == nil || closed["status"] != "closed" {
		t.Fatalf("missing close timestamp %v", closed)
	}
	callAPI(t, a, collaborator, "POST", path+"/reopen", "", 404)
	callAPI(t, a, owner, "POST", path+"/reopen", "", 200)
	callAPI(t, a, owner, "POST", path+"/reopen", "", 409)
	active := callAPI(t, a, collaborator, "GET", path, "", 200)
	if value, exists := active["closedAt"]; !exists || value != nil || active["status"] != "active" || active["stage"] != "trial" {
		t.Fatalf("invalid reopened case %v", active)
	}
	var version int
	if err := a.DB.QueryRow(context.Background(), `SELECT version FROM cases WHERE id=$1`, id).Scan(&version); err != nil || version != 3 {
		t.Fatal("unexpected case version", version, err)
	}
	callAPI(t, a, owner, "POST", "/conflict-checks", `{"names":["张三"]}`, 404)
}
