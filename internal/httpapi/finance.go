package httpapi

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

type financialEntryInput struct {
	CaseID      *uuid.UUID `json:"caseId"`
	EntryType   string     `json:"entryType"`
	Amount      string     `json:"amount"`
	Currency    string     `json:"currency"`
	OccurredOn  string     `json:"occurredOn"`
	Category    string     `json:"category"`
	Description string     `json:"description"`
}

func (a *API) listFinancialEntries(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	query := r.URL.Query()
	from, to, ok := financialDateRange(w, r, query.Get("from"), query.Get("to"))
	if !ok {
		return
	}
	currency, ok := financialCurrencyFilter(w, r, query.Get("currency"))
	if !ok {
		return
	}
	rows, err := a.DB.Query(r.Context(), `
		SELECT id,case_id,entry_type,amount_minor,currency,occurred_on,category,coalesce(description,''),created_at,updated_at
		FROM financial_entries WHERE owner_id=$1 AND deleted_at IS NULL
		AND ($2::date IS NULL OR occurred_on >= $2) AND ($3::date IS NULL OR occurred_on <= $3)
		AND ($4::text='' OR currency=$4)
		ORDER BY occurred_on DESC,created_at DESC,id LIMIT 500`, user.ID, from, to, currency)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id uuid.UUID
		var caseID *uuid.UUID
		var entryType, currency, category, description string
		var amount int64
		var occurredOn time.Time
		var createdAt, updatedAt time.Time
		if err := rows.Scan(&id, &caseID, &entryType, &amount, &currency, &occurredOn, &category, &description, &createdAt, &updatedAt); err != nil {
			writeServerError(w, r, err)
			return
		}
		items = append(items, map[string]any{"id": id, "caseId": caseID, "entryType": entryType, "amount": formatAmountMinor(amount), "currency": currency, "occurredOn": occurredOn.Format(time.DateOnly), "category": category, "description": description, "createdAt": createdAt, "updatedAt": updatedAt})
	}
	if err := rows.Err(); err != nil {
		writeServerError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *API) createFinancialEntry(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	var input financialEntryInput
	if err := decodeJSON(r, &input); err != nil || input.EntryType == "" || input.Amount == "" || input.OccurredOn == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "entryType, amount and occurredOn are required")
		return
	}
	if input.EntryType != "income" && input.EntryType != "expense" {
		writeError(w, r, http.StatusBadRequest, "INVALID_ENTRY_TYPE", "entryType must be income or expense")
		return
	}
	minor, err := parseAmountMinor(input.Amount)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_AMOUNT", err.Error())
		return
	}
	date, err := time.Parse(time.DateOnly, input.OccurredOn)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_DATE", "occurredOn must be YYYY-MM-DD")
		return
	}
	if input.Currency == "" {
		input.Currency = "CNY"
	}
	input.Currency = strings.ToUpper(strings.TrimSpace(input.Currency))
	if !validCurrency(input.Currency) {
		writeError(w, r, http.StatusBadRequest, "INVALID_CURRENCY", "currency must be a three-letter code")
		return
	}
	if input.Category == "" {
		input.Category = "general"
	}
	if input.CaseID != nil {
		owner, accessErr := a.isCaseOwner(r.Context(), user.ID, *input.CaseID)
		if accessErr != nil {
			writeServerError(w, r, accessErr)
			return
		}
		if !owner {
			writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "case not found")
			return
		}
	}
	var id uuid.UUID
	err = a.DB.QueryRow(r.Context(), `INSERT INTO financial_entries(owner_id,case_id,entry_type,amount_minor,currency,occurred_on,category,description) VALUES($1,$2,$3,$4,$5,$6,$7,$8) RETURNING id`, user.ID, input.CaseID, input.EntryType, minor, input.Currency, date, input.Category, nullableString(input.Description)).Scan(&id)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "create", "financial_entry", &id, nil)
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "amount": formatAmountMinor(minor), "currency": input.Currency})
}

func (a *API) updateFinancialEntry(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUIDParam(r, "entryID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid entry id")
		return
	}
	user, _ := currentUser(r.Context())
	var input financialEntryInput
	if err := decodeJSON(r, &input); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "invalid financial entry body")
		return
	}
	if input.EntryType != "" && input.EntryType != "income" && input.EntryType != "expense" {
		writeError(w, r, http.StatusBadRequest, "INVALID_ENTRY_TYPE", "entryType must be income or expense")
		return
	}
	if input.Currency != "" {
		input.Currency = strings.ToUpper(strings.TrimSpace(input.Currency))
		if !validCurrency(input.Currency) {
			writeError(w, r, http.StatusBadRequest, "INVALID_CURRENCY", "currency must be a three-letter code")
			return
		}
	}
	var minor any
	if input.Amount != "" {
		v, e := parseAmountMinor(input.Amount)
		if e != nil {
			writeError(w, r, http.StatusBadRequest, "INVALID_AMOUNT", e.Error())
			return
		}
		minor = v
	}
	var date any
	if input.OccurredOn != "" {
		v, e := time.Parse(time.DateOnly, input.OccurredOn)
		if e != nil {
			writeError(w, r, http.StatusBadRequest, "INVALID_DATE", "occurredOn must be YYYY-MM-DD")
			return
		}
		date = v
	}
	res, err := a.DB.Exec(r.Context(), `UPDATE financial_entries SET entry_type=COALESCE(NULLIF($1,''),entry_type),amount_minor=COALESCE($2,amount_minor),currency=COALESCE(NULLIF($3,''),currency),occurred_on=COALESCE($4,occurred_on),category=COALESCE(NULLIF($5,''),category),description=COALESCE($6,description),updated_at=now() WHERE id=$7 AND owner_id=$8 AND deleted_at IS NULL`, input.EntryType, minor, input.Currency, date, input.Category, nullableString(input.Description), id, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if res.RowsAffected() == 0 {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "financial entry not found")
		return
	}
	a.audit(r.Context(), &user.ID, "update", "financial_entry", &id, nil)
	writeJSON(w, http.StatusOK, map[string]any{"id": id})
}

func (a *API) financeSummary(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	query := r.URL.Query()
	fromValue, toValue := query.Get("from"), query.Get("to")
	now := time.Now().UTC()
	if fromValue == "" {
		fromValue = now.AddDate(0, -1, 0).Format(time.DateOnly)
	}
	if toValue == "" {
		toValue = now.Format(time.DateOnly)
	}
	from, to, ok := financialDateRange(w, r, fromValue, toValue)
	if !ok {
		return
	}
	currency, ok := financialCurrencyFilter(w, r, query.Get("currency"))
	if !ok {
		return
	}
	if currency == "" {
		currency = "CNY"
	}
	var income, expense, balance string
	err := a.DB.QueryRow(r.Context(), `
		SELECT (income*0.01)::text,(expense*0.01)::text,((income-expense)*0.01)::text
		FROM (SELECT coalesce(sum(amount_minor) FILTER(WHERE entry_type='income'),0) AS income,
		             coalesce(sum(amount_minor) FILTER(WHERE entry_type='expense'),0) AS expense
		      FROM financial_entries WHERE owner_id=$1 AND deleted_at IS NULL
		      AND occurred_on BETWEEN $2::date AND $3::date AND currency=$4) totals`, user.ID, from, to, currency).Scan(&income, &expense, &balance)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"from": fromValue, "to": toValue, "timezone": "UTC", "currency": currency, "income": income, "expense": expense, "balance": balance})
}

func financialDateRange(w http.ResponseWriter, r *http.Request, fromValue, toValue string) (*time.Time, *time.Time, bool) {
	from, err := parseDate(fromValue)
	if err != nil || (from == nil && fromValue != "") {
		writeError(w, r, http.StatusBadRequest, "INVALID_DATE", "from must be YYYY-MM-DD")
		return nil, nil, false
	}
	to, err := parseDate(toValue)
	if err != nil || (to == nil && toValue != "") {
		writeError(w, r, http.StatusBadRequest, "INVALID_DATE", "to must be YYYY-MM-DD")
		return nil, nil, false
	}
	if from != nil && to != nil && from.After(*to) {
		writeError(w, r, http.StatusBadRequest, "INVALID_DATE_RANGE", "from must not be after to")
		return nil, nil, false
	}
	return from, to, true
}

func financialCurrencyFilter(w http.ResponseWriter, r *http.Request, value string) (string, bool) {
	if value == "" {
		return "", true
	}
	currency := strings.ToUpper(strings.TrimSpace(value))
	if !validCurrency(currency) {
		writeError(w, r, http.StatusBadRequest, "INVALID_CURRENCY", "currency must be a three-letter code")
		return "", false
	}
	return currency, true
}

func parseAmountMinor(value string) (int64, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, fmt.Errorf("amount is required")
	}
	if strings.HasPrefix(value, "-") {
		return 0, fmt.Errorf("amount cannot be negative")
	}
	value = strings.TrimPrefix(value, "+")
	if value == "" {
		return 0, fmt.Errorf("invalid decimal value")
	}
	whole, fraction, _ := strings.Cut(value, ".")
	if len(fraction) > 2 || value == "." || strings.Contains(fraction, ".") {
		return 0, fmt.Errorf("value supports at most two decimals")
	}
	if whole == "" {
		whole = "0"
	}
	if !allDigits(whole) || (fraction != "" && !allDigits(fraction)) {
		return 0, fmt.Errorf("invalid decimal value")
	}
	for len(fraction) < 2 {
		fraction += "0"
	}
	wholeValue, err := strconv.ParseInt(whole, 10, 64)
	if err != nil || wholeValue > (1<<62)/100 {
		return 0, fmt.Errorf("value is too large")
	}
	fractionValue, _ := strconv.ParseInt(fraction, 10, 64)
	return wholeValue*100 + fractionValue, nil
}

func allDigits(value string) bool {
	if value == "" {
		return false
	}
	for _, character := range value {
		if character < '0' || character > '9' {
			return false
		}
	}
	return true
}

func validCurrency(value string) bool {
	if len(value) != 3 {
		return false
	}
	for _, character := range value {
		if character < 'A' || character > 'Z' {
			return false
		}
	}
	return true
}

func formatAmountMinor(value int64) string {
	if value < 0 {
		value = -value
		return fmt.Sprintf("-%d.%02d", value/100, value%100)
	}
	return fmt.Sprintf("%d.%02d", value/100, value%100)
}

func csvSafeField(value string) string {
	if value != "" && strings.ContainsRune("=+-@", rune(value[0])) {
		return "'" + value
	}
	return value
}
