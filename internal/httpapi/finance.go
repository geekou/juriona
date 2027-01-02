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
	rows, err := a.DB.Query(r.Context(), `
		SELECT id,case_id,entry_type,amount_minor,occurred_on,category,coalesce(description,''),created_at,updated_at
		FROM financial_entries WHERE owner_id=$1 AND deleted_at IS NULL
		AND ($2::date IS NULL OR occurred_on >= $2) AND ($3::date IS NULL OR occurred_on <= $3)
		ORDER BY occurred_on DESC,created_at DESC,id LIMIT 500`, user.ID, from, to)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id uuid.UUID
		var caseID *uuid.UUID
		var entryType, category, description string
		var amount int64
		var occurredOn time.Time
		var createdAt, updatedAt time.Time
		if err := rows.Scan(&id, &caseID, &entryType, &amount, &occurredOn, &category, &description, &createdAt, &updatedAt); err != nil {
			writeServerError(w, r, err)
			return
		}
		items = append(items, map[string]any{"id": id, "caseId": caseID, "entryType": entryType, "amount": formatAmountMinor(amount), "occurredOn": occurredOn.Format(time.DateOnly), "category": category, "description": description, "createdAt": createdAt, "updatedAt": updatedAt})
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
	err = a.DB.QueryRow(r.Context(), `INSERT INTO financial_entries(owner_id,case_id,entry_type,amount_minor,occurred_on,category,description) VALUES($1,$2,$3,$4,$5,$6,$7) RETURNING id`, user.ID, input.CaseID, input.EntryType, minor, date, input.Category, nullableString(input.Description)).Scan(&id)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "create", "financial_entry", &id, nil)
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "amount": formatAmountMinor(minor)})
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
	res, err := a.DB.Exec(r.Context(), `UPDATE financial_entries SET entry_type=COALESCE(NULLIF($1,''),entry_type),amount_minor=COALESCE($2,amount_minor),occurred_on=COALESCE($3,occurred_on),category=COALESCE(NULLIF($4,''),category),description=COALESCE($5,description),updated_at=now() WHERE id=$6 AND owner_id=$7 AND deleted_at IS NULL`, input.EntryType, minor, date, input.Category, nullableString(input.Description), id, user.ID)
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

func (a *API) deleteFinancialEntry(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUIDParam(r, "entryID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid entry id")
		return
	}
	user, _ := currentUser(r.Context())
	result, err := a.DB.Exec(r.Context(), `UPDATE financial_entries SET deleted_at=now(),updated_at=now()
		WHERE id=$1 AND owner_id=$2 AND deleted_at IS NULL
		AND EXISTS (SELECT 1 FROM users WHERE id=$2 AND status='active')`, id, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if result.RowsAffected() == 0 {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "financial entry not found")
		return
	}
	a.audit(r.Context(), &user.ID, "delete", "financial_entry", &id, nil)
	w.WriteHeader(http.StatusNoContent)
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
	var income, expense, balance string
	var excludedLegacyEntryCount int64
	// Retain the previous summary's default accounting unit. Historical
	// entries in a different currency are never added to these totals.
	err := a.DB.QueryRow(r.Context(), `
		SELECT (income*0.01)::text,(expense*0.01)::text,((income-expense)*0.01)::text,excluded
		FROM (SELECT coalesce(sum(amount_minor) FILTER(WHERE entry_type='income' AND currency='CNY'),0) AS income,
		             coalesce(sum(amount_minor) FILTER(WHERE entry_type='expense' AND currency='CNY'),0) AS expense,
		             count(*) FILTER(WHERE currency<>'CNY') AS excluded
		      FROM financial_entries WHERE owner_id=$1 AND deleted_at IS NULL
		      AND occurred_on BETWEEN $2::date AND $3::date) totals`, user.ID, from, to).Scan(&income, &expense, &balance, &excludedLegacyEntryCount)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"from": fromValue, "to": toValue, "timezone": "UTC", "income": income, "expense": expense, "balance": balance, "excludedLegacyEntryCount": excludedLegacyEntryCount})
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
