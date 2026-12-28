package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"testing"
)

func TestCaseStatistics(t *testing.T) {
	a := testAPI(t)
	owner := testUser(t, a, "lawyer")
	colleague := testUser(t, a, "lawyer")
	manager := testUser(t, a, "admin")
	ctx := context.Background()
	create := func(u User, createdAt, status string, deleted bool) string {
		t.Helper()
		id := callAPI(t, a, u, http.MethodPost, "/cases", `{"title":"统计测试案件","intakeDate":"2023-01-01"}`, 201)["id"].(string)
		_, err := a.DB.Exec(ctx, `UPDATE cases SET created_at=$2::timestamptz,status=$3,deleted_at=CASE WHEN $4 THEN now() END WHERE id=$1`, id, createdAt, status, deleted)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	create(owner, "2025-12-31T15:59:59Z", "archived", false)
	create(owner, "2025-12-31T16:00:00Z", "active", false)
	create(owner, "2026-01-31T16:00:00Z", "closed", false)
	create(owner, "2026-02-07T16:00:00Z", "active", true)
	create(colleague, "2026-02-07T16:00:00Z", "active", false)
	shared := create(colleague, "2026-02-08T16:00:00Z", "active", false)
	sharedPath := "/cases/" + shared + "/collaborators"
	callAPI(t, a, colleague, http.MethodPost, sharedPath, fmt.Sprintf(`{"email":%q}`, owner.Email), 201)

	const path = "/cases/statistics"
	result := callAPI(t, a, owner, http.MethodGet, path+"?year=2026", "", 200)
	if result["year"] != float64(2026) || result["timezone"] != "Asia/Shanghai" {
		t.Fatalf("unexpected statistics period: %v", result)
	}
	years := result["yearly"].([]any)
	if len(years) != 2 {
		t.Fatalf("unexpected yearly totals: %v", years)
	}
	for i, count := range []int{1, 3} {
		item := years[i].(map[string]any)
		if item["year"] != float64(2025+i) || item["count"] != float64(count) {
			t.Errorf("unexpected yearly total: %v", item)
		}
	}
	assertMonths := func(result map[string]any, counts map[int]int) {
		t.Helper()
		months := result["monthly"].([]any)
		if len(months) != 12 {
			t.Fatalf("expected 12 months, got %v", months)
		}
		for i, value := range months {
			month := i + 1
			item := value.(map[string]any)
			if item["month"] != float64(month) || item["count"] != float64(counts[month]) {
				t.Errorf("unexpected month %d: %v", month, item)
			}
		}
	}
	assertMonths(result, map[int]int{1: 1, 2: 2})
	assertMonths(callAPI(t, a, owner, http.MethodGet, path+"?year=2025", "", 200), map[int]int{12: 1})
	assertMonths(callAPI(t, a, owner, http.MethodGet, path+"?year=2023", "", 200), nil)
	callAPI(t, a, colleague, http.MethodDelete, sharedPath+"/"+owner.ID.String(), "", 204)
	assertMonths(callAPI(t, a, owner, http.MethodGet, path+"?year=2026", "", 200), map[int]int{1: 1, 2: 1})

	empty := callAPI(t, a, manager, http.MethodGet, path, "", 200)
	var currentYear int
	if err := a.DB.QueryRow(ctx, `SELECT extract(year FROM now() AT TIME ZONE 'Asia/Shanghai')::int`).Scan(&currentYear); err != nil {
		t.Fatal(err)
	}
	if empty["year"] != float64(currentYear) || len(empty["yearly"].([]any)) != 0 {
		t.Fatalf("unexpected default year or visible cases: %v", empty)
	}
	assertMonths(empty, nil)
	for _, value := range []string{"", "abc", "0000", "20260"} {
		callAPI(t, a, owner, http.MethodGet, path+"?year="+value, "", 400)
	}
}
