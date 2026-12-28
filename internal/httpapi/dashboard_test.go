package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestDashboardUpcomingHearings(t *testing.T) {
	a := testAPI(t)
	owner := testUser(t, a, "lawyer")
	collaborator := testUser(t, a, "lawyer")
	outsider := testUser(t, a, "lawyer")
	ctx := context.Background()
	var now time.Time
	if err := a.DB.QueryRow(ctx, `SELECT date_trunc('second', now())`).Scan(&now); err != nil {
		t.Fatal(err)
	}

	create := func(user User, title string, offset time.Duration) string {
		t.Helper()
		body := fmt.Sprintf(`{"title":%q,"hearingAt":%q,"courtName":"某区人民法院","courtCaseNumber":"民初10号","courtDivision":"民庭"}`, title, now.Add(offset).Format(time.RFC3339))
		return callAPI(t, a, user, http.MethodPost, "/cases", body, 201)["id"].(string)
	}
	later := create(owner, "较晚开庭", 7*24*time.Hour-time.Minute)
	shared := create(collaborator, "协作案件", 48*time.Hour)
	soon := create(owner, "最早开庭", 2*time.Hour)
	closed := create(owner, "已结案", 3*time.Hour)
	deleted := create(owner, "已删除", 4*time.Hour)
	create(owner, "超出七天", 7*24*time.Hour+time.Minute)
	create(owner, "已过期开庭", -time.Hour)
	create(outsider, "无权访问", 5*time.Hour)
	callAPI(t, a, owner, http.MethodPost, "/cases", `{"title":"没有开庭时间"}`, 201)
	callAPI(t, a, owner, http.MethodPost, "/cases/"+closed+"/close", "", 200)
	if _, err := a.DB.Exec(ctx, `UPDATE cases SET deleted_at=now() WHERE id=$1`, deleted); err != nil {
		t.Fatal(err)
	}
	sharedPath := "/cases/" + shared + "/collaborators"
	callAPI(t, a, collaborator, http.MethodPost, sharedPath, fmt.Sprintf(`{"email":%q}`, owner.Email), 201)

	assertHearings := func(want ...string) []any {
		t.Helper()
		dashboard := callAPI(t, a, owner, http.MethodGet, "/dashboard", "", 200)
		items, ok := dashboard["upcomingHearings"].([]any)
		if !ok || len(items) != len(want) {
			t.Fatalf("upcomingHearings = %v, want case IDs %v", dashboard["upcomingHearings"], want)
		}
		for i, id := range want {
			if got := items[i].(map[string]any)["caseId"]; got != id {
				t.Errorf("upcomingHearings[%d].caseId = %v, want %s", i, got, id)
			}
		}
		return items
	}
	first := assertHearings(soon, shared, later)[0].(map[string]any)
	if first["hearingAt"] != now.Add(2*time.Hour).UTC().Format(time.RFC3339) || first["title"] != "最早开庭" ||
		first["courtName"] != "某区人民法院" || first["courtCaseNumber"] != "民初10号" || first["courtDivision"] != "民庭" {
		t.Fatalf("unexpected hearing summary: %v", first)
	}
	callAPI(t, a, collaborator, http.MethodDelete, sharedPath+"/"+owner.ID.String(), "", 204)
	callAPI(t, a, owner, http.MethodPatch, "/cases/"+soon, `{"hearingAt":null}`, 200)
	assertHearings(later)
	callAPI(t, a, owner, http.MethodPatch, "/cases/"+later, `{"hearingAt":null}`, 200)
	assertHearings()
}
