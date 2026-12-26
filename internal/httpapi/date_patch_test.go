package httpapi

import (
	"fmt"
	"testing"
)

func TestClearDates(t *testing.T) {
	a := testAPI(t)
	owner := testUser(t, a, "lawyer")
	other := testUser(t, a, "lawyer")
	id := callAPI(t, a, owner, "POST", "/cases", `{"title":"期限测试"}`, 201)["id"].(string)
	root := "/cases/" + id
	callAPI(t, a, owner, "POST", root+"/collaborators", `{"email":"`+other.Email+`"}`, 201)
	shared := `"caseId":"` + id + `","visibility":"collaborative"`
	for _, tc := range []struct {
		path, field, extra, initial, next string
	}{
		{"/tasks", "dueAt", shared, "2027-02-01T09:00:00Z", "2027-02-02T09:00:00Z"},
		{"/calendar-events", "endsAt", shared + `,"startsAt":"2027-02-01T08:00:00Z"`, "2027-02-01T09:00:00Z", "2027-02-02T09:00:00Z"},
		{root + "/matters", "dueDate", `"matterType":"other"`, "2027-02-01", "2027-02-02"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			body := fmt.Sprintf(`{"title":"期限测试",%s,"%s":"%s"}`, tc.extra, tc.field, tc.initial)
			created := callAPI(t, a, owner, "POST", tc.path, body, 201)
			path := tc.path + "/" + created["id"].(string)
			read := func() any {
				t.Helper()
				rows := callAPI(t, a, owner, "GET", tc.path, "", 200)["items"].([]any)
				for _, item := range rows {
					row := item.(map[string]any)
					if row["id"] == created["id"] {
						if v, ok := row[tc.field]; ok {
							return v
						}
					}
				}
				t.Fatal("missing resource or date field")
				return nil
			}
			initial := read()
			callAPI(t, a, owner, "PATCH", path, `{"title":"已调整"}`, 200)
			callAPI(t, a, owner, "PATCH", path, `{"`+tc.field+`":"invalid"}`, 400)
			if initial == nil || read() != initial {
				t.Fatal("omitted or invalid date changed the original value")
			}
			clear := `{"` + tc.field + `":null}`
			callAPI(t, a, owner, "PATCH", path, clear, 200)
			if got := read(); got != nil {
				t.Fatalf("explicit null retained %v", got)
			}
			callAPI(t, a, owner, "PATCH", path, `{"`+tc.field+`":"`+tc.next+`"}`, 200)
			if got := read(); got == nil || got == initial {
				t.Fatalf("date update failed: %v", got)
			}
			if tc.field == "dueDate" {
				callAPI(t, a, other, "PATCH", path, clear, 403)
				if read() == nil {
					t.Fatal("matter date was cleared by collaborator")
				}
				return
			}
			if tc.field == "endsAt" {
				callAPI(t, a, other, "PATCH", path, `{"startsAt":"2027-02-03T08:00:00Z"}`, 400)
				clear = `{"startsAt":"2027-02-03T08:00:00Z","endsAt":null}`
			}
			callAPI(t, a, other, "PATCH", path, clear, 200)
			if got := read(); got != nil {
				t.Fatalf("collaborative update retained %v", got)
			}
		})
	}
}
