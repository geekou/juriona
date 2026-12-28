package httpapi

import (
	"fmt"
	"net/http"
	"testing"
)

func TestFinanceLedger(t *testing.T) {
	a := testAPI(t)
	owner := testUser(t, a, "lawyer")
	other := testUser(t, a, "lawyer")
	create := func(user User, entryType, amount, date, currency string) string {
		t.Helper()
		body := fmt.Sprintf(`{"entryType":%q,"amount":%q,"occurredOn":%q,"currency":%q}`, entryType, amount, date, currency)
		return callAPI(t, a, user, http.MethodPost, "/financial-entries", body, 201)["id"].(string)
	}
	income := create(owner, "income", "120.50", "2026-12-01", "")
	expense := create(owner, "expense", "30.25", "2026-12-31", "CNY")
	create(owner, "income", "45.12", "2026-12-15", "USD")
	create(owner, "income", "200.00", "2027-01-01", "CNY")
	create(other, "income", "500.00", "2026-12-15", "CNY")

	const rangeQuery = "?from=2026-12-01&to=2026-12-31"
	ledger := callAPI(t, a, owner, http.MethodGet, "/financial-entries"+rangeQuery, "", 200)["items"].([]any)
	if len(ledger) != 3 || ledger[0].(map[string]any)["id"] != expense || ledger[2].(map[string]any)["id"] != income {
		t.Fatalf("unexpected range results: %v", ledger)
	}
	filtered := callAPI(t, a, owner, http.MethodGet, "/financial-entries?to=2026-12-01&currency=cny", "", 200)["items"].([]any)
	if len(filtered) != 1 || filtered[0].(map[string]any)["id"] != income {
		t.Fatalf("unexpected date and currency filter results: %v", filtered)
	}
	all := callAPI(t, a, owner, http.MethodGet, "/financial-entries", "", 200)["items"].([]any)
	if len(all) != 4 {
		t.Fatalf("unfiltered list did not return all owned entries: %v", all)
	}

	assertSummary := func(query, currency, income, expense, balance string) {
		t.Helper()
		result := callAPI(t, a, owner, http.MethodGet, "/finance/summary"+query, "", 200)
		if result["currency"] != currency || result["income"] != income || result["expense"] != expense || result["balance"] != balance {
			t.Fatalf("unexpected ledger summary: %v", result)
		}
	}
	assertSummary(rangeQuery, "CNY", "120.50", "30.25", "90.25")
	assertSummary(rangeQuery+"&currency=usd", "USD", "45.12", "0.00", "45.12")
	callAPI(t, a, owner, http.MethodPatch, "/financial-entries/"+expense, `{"amount":"130.25"}`, 200)
	assertSummary(rangeQuery, "CNY", "120.50", "130.25", "-9.75")
	assertSummary("?from=2025-12-01&to=2025-12-31", "CNY", "0.00", "0.00", "0.00")

	for _, path := range []string{"/financial-entries", "/finance/summary"} {
		callAPI(t, a, owner, http.MethodGet, path+"?from=2026-12-31&to=2026-12-01", "", 400)
		callAPI(t, a, owner, http.MethodGet, path+"?from=2026-02-30", "", 400)
	}
	callAPI(t, a, owner, http.MethodGet, "/bills", "", 404)
	callAPI(t, a, owner, http.MethodGet, "/bills/"+income+"/items", "", 404)
	callAPI(t, a, owner, http.MethodPost, "/bills/"+income+"/payments", `{}`, 404)
}
