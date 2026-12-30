package httpapi

import (
	"context"
	"encoding/csv"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFinanceLedger(t *testing.T) {
	a := testAPI(t)
	owner := testUser(t, a, "lawyer")
	other := testUser(t, a, "lawyer")
	create := func(user User, entryType, amount, date string) string {
		t.Helper()
		body := fmt.Sprintf(`{"entryType":%q,"amount":%q,"occurredOn":%q}`, entryType, amount, date)
		result := callAPI(t, a, user, http.MethodPost, "/financial-entries", body, 201)
		if _, exists := result["currency"]; exists {
			t.Fatal("unexpected currency in created entry")
		}
		return result["id"].(string)
	}
	income := create(owner, "income", "120.50", "2026-12-01")
	expense := create(owner, "expense", "30.25", "2026-12-31")
	create(owner, "income", "45.12", "2026-12-15")
	create(owner, "income", "200.00", "2027-01-01")
	create(other, "income", "500.00", "2026-12-15")

	const rangeQuery = "?from=2026-12-01&to=2026-12-31"
	ledger := callAPI(t, a, owner, http.MethodGet, "/financial-entries"+rangeQuery, "", 200)["items"].([]any)
	if len(ledger) != 3 || ledger[0].(map[string]any)["id"] != expense || ledger[2].(map[string]any)["id"] != income {
		t.Fatalf("unexpected range results: %v", ledger)
	}
	filtered := callAPI(t, a, owner, http.MethodGet, "/financial-entries?to=2026-12-01", "", 200)["items"].([]any)
	if len(filtered) != 1 || filtered[0].(map[string]any)["id"] != income {
		t.Fatalf("unexpected date filter results: %v", filtered)
	}
	all := callAPI(t, a, owner, http.MethodGet, "/financial-entries", "", 200)["items"].([]any)
	if len(all) != 4 {
		t.Fatalf("unfiltered list did not return all owned entries: %v", all)
	}

	assertSummary := func(query, income, expense, balance string) {
		t.Helper()
		result := callAPI(t, a, owner, http.MethodGet, "/finance/summary"+query, "", 200)
		if _, exists := result["currency"]; exists || result["income"] != income || result["expense"] != expense || result["balance"] != balance {
			t.Fatalf("unexpected ledger summary: %v", result)
		}
	}
	assertSummary(rangeQuery, "165.62", "30.25", "135.37")
	for _, row := range ledger {
		if _, exists := row.(map[string]any)["currency"]; exists {
			t.Fatal("unexpected currency in ledger")
		}
	}
	callAPI(t, a, owner, "POST", "/financial-entries", `{"entryType":"income","amount":"45.12","occurredOn":"2026-12-15","currency":"USD"}`, 400)
	callAPI(t, a, owner, "PATCH", "/financial-entries/"+expense, `{"currency":"USD"}`, 400)
	callAPI(t, a, owner, http.MethodPatch, "/financial-entries/"+expense, `{"amount":"130.25"}`, 200)
	assertSummary(rangeQuery, "165.62", "130.25", "35.37")
	assertSummary("?from=2025-12-01&to=2025-12-31", "0.00", "0.00", "0.00")

	ctx := context.Background()
	exported := callAPI(t, a, owner, "POST", "/exports", `{"exportType":"financial_entries","filters":{"from":"2026-12-01","to":"2026-12-31"}}`, 202)
	if err := a.runExportJob(ctx, mustJSON(map[string]any{"exportId": exported["id"]})); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/api/v1/exports/"+exported["id"].(string)+"/content", nil)
	records, err := csv.NewReader(mobileAIRequest(t, a, owner, r, 200).Body).ReadAll()
	if err != nil || len(records) != 4 || strings.Join(records[0], ",") != "id,case_id,entry_type,amount,occurred_on,category,description" || records[1][3] != "130.25" {
		t.Fatalf("unexpected financial CSV: %v, %v", records, err)
	}
	if _, err := a.DB.Exec(ctx, `UPDATE financial_entries SET currency='USD' WHERE id=$1`, ledger[1].(map[string]any)["id"]); err != nil {
		t.Fatal(err)
	}
	assertSummary(rangeQuery, "120.50", "130.25", "-9.75")
	summary := callAPI(t, a, owner, "GET", "/finance/summary"+rangeQuery, "", 200)
	if summary["excludedLegacyEntryCount"] != float64(1) {
		t.Fatal("legacy entry count missing", summary)
	}

	for _, path := range []string{"/financial-entries", "/finance/summary"} {
		callAPI(t, a, owner, http.MethodGet, path+"?from=2026-12-31&to=2026-12-01", "", 400)
		callAPI(t, a, owner, http.MethodGet, path+"?from=2026-02-30", "", 400)
	}
	callAPI(t, a, owner, http.MethodGet, "/bills", "", 404)
	callAPI(t, a, owner, http.MethodGet, "/bills/"+income+"/items", "", 404)
	callAPI(t, a, owner, http.MethodPost, "/bills/"+income+"/payments", `{}`, 404)
}
