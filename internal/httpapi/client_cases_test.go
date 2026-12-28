package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"testing"
)

func TestListClientCases(t *testing.T) {
	a := testAPI(t)
	owner := testUser(t, a, "lawyer")
	other := testUser(t, a, "lawyer")
	ctx := context.Background()
	clientID := callAPI(t, a, owner, http.MethodPost, "/clients", `{"name":"张三"}`, 201)["id"].(string)
	path := "/clients/" + clientID + "/cases"
	assertEmpty := func() {
		t.Helper()
		result := callAPI(t, a, owner, http.MethodGet, path, "", 200)
		items, ok := result["items"].([]any)
		if !ok || len(items) != 0 || result["total"] != float64(0) {
			t.Fatalf("expected empty list, got %v", result)
		}
	}
	assertEmpty()
	callAPI(t, a, other, http.MethodGet, path, "", 404)
	callAPI(t, a, owner, http.MethodGet, "/clients/not-a-uuid/cases", "", 400)

	engagement := callAPI(t, a, owner, http.MethodPost, "/cases", fmt.Sprintf(`{"title":"只有委托","clientId":%q}`, clientID), 201)["id"].(string)
	party := callAPI(t, a, owner, http.MethodPost, "/cases", fmt.Sprintf(`{"title":"只有当事人","parties":[{"name":"张三","partyRole":"defendant","clientId":%q}]}`, clientID), 201)["id"].(string)
	both := callAPI(t, a, owner, http.MethodPost, "/cases", fmt.Sprintf(`{
		"title":"两种关联","caseNumber":"J-10","clientId":%q,
		"parties":[{"name":"张三","partyRole":"plaintiff","useCaseClient":true},
			{"name":"张三","partyRole":"plaintiff","useCaseClient":true},
			{"name":"张三","partyRole":"appellant","useCaseClient":true}]
	}`, clientID), 201)["id"].(string)
	callAPI(t, a, owner, http.MethodPost, "/cases/"+both+"/close", "", 200)
	callAPI(t, a, owner, http.MethodPost, "/cases", `{"title":"同名但未关联","parties":[{"name":"张三","partyRole":"plaintiff"}]}`, 201)
	deleted := callAPI(t, a, owner, http.MethodPost, "/cases", fmt.Sprintf(`{"title":"已删除","clientId":%q}`, clientID), 201)["id"].(string)
	if _, err := a.DB.Exec(ctx, `UPDATE cases SET deleted_at=now() WHERE id=$1`, deleted); err != nil {
		t.Fatal(err)
	}
	otherCase := callAPI(t, a, other, http.MethodPost, "/cases", `{"title":"他人案件"}`, 201)["id"].(string)
	// A stored party link does not grant access to the case.
	if _, err := a.DB.Exec(ctx, `INSERT INTO case_parties(case_id,client_id,name,party_role) VALUES($1,$2,'张三','third_party')`, otherCase, clientID); err != nil {
		t.Fatal(err)
	}
	result := callAPI(t, a, owner, http.MethodGet, path, "", 200)
	items := result["items"].([]any)
	if len(items) != 3 || result["total"] != float64(3) {
		t.Fatalf("expected three distinct cases, got %v", result)
	}
	for i, want := range []struct {
		id         string
		engagement bool
		roles      []any
	}{
		{both, true, []any{"appellant", "plaintiff"}},
		{party, false, []any{"defendant"}},
		{engagement, true, []any{}},
	} {
		item := items[i].(map[string]any)
		if item["id"] != want.id || item["isEngagementClient"] != want.engagement || !reflect.DeepEqual(item["partyRoles"], want.roles) {
			t.Errorf("unexpected case at position %d: %v", i, item)
		}
	}
	if item := items[0].(map[string]any); item["status"] != "closed" || item["caseNumber"] != "J-10" {
		t.Errorf("unexpected case summary: %v", item)
	}

	collaborators := "/cases/" + otherCase + "/collaborators"
	callAPI(t, a, other, http.MethodPost, collaborators, fmt.Sprintf(`{"email":%q}`, owner.Email), 201)
	result = callAPI(t, a, owner, http.MethodGet, path, "", 200)
	if result["total"] != float64(4) {
		t.Errorf("expected collaborative case, got %v", result)
	}
	callAPI(t, a, other, http.MethodDelete, collaborators+"/"+owner.ID.String(), "", 204)
	callAPI(t, a, owner, http.MethodPatch, "/cases/"+engagement, `{"clientId":null}`, 200)
	result = callAPI(t, a, owner, http.MethodGet, path, "", 200)
	if result["total"] != float64(2) {
		t.Errorf("expected revoked and removed links to disappear, got %v", result)
	}
}
