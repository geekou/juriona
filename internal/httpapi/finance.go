package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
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

type billInput struct {
	CaseID     *uuid.UUID `json:"caseId"`
	ClientID   *uuid.UUID `json:"clientId"`
	BillNumber string     `json:"billNumber"`
	Currency   string     `json:"currency"`
	IssuedOn   string     `json:"issuedOn"`
	DueOn      string     `json:"dueOn"`
	Notes      string     `json:"notes"`
	Status     string     `json:"status"`
}

type billItemInput struct {
	Description string `json:"description"`
	Quantity    string `json:"quantity"`
	UnitAmount  string `json:"unitAmount"`
}

type billPaymentInput struct {
	Amount string `json:"amount"`
	PaidOn string `json:"paidOn"`
	Note   string `json:"note"`
}

type billExecutor interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

func (a *API) listFinancialEntries(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	rows, err := a.DB.Query(r.Context(), `SELECT id,case_id,entry_type,amount_minor,currency,occurred_on,category,coalesce(description,''),created_at,updated_at FROM financial_entries WHERE owner_id=$1 AND deleted_at IS NULL ORDER BY occurred_on DESC,created_at DESC LIMIT 500`, user.ID)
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
		items = append(items, map[string]any{"id": id, "caseId": caseID, "entryType": entryType, "amount": formatAmountMinor(amount), "currency": currency, "occurredOn": occurredOn.Format("2006-01-02"), "category": category, "description": description, "createdAt": createdAt, "updatedAt": updatedAt})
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
	date, err := time.Parse("2006-01-02", input.OccurredOn)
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
	id, err := uuid.Parse(chi.URLParam(r, "entryID"))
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
		v, e := time.Parse("2006-01-02", input.OccurredOn)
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
	from := r.URL.Query().Get("from")
	to := r.URL.Query().Get("to")
	if from == "" {
		from = time.Now().UTC().AddDate(0, -1, 0).Format("2006-01-02")
	}
	if to == "" {
		to = time.Now().UTC().Format("2006-01-02")
	}
	if _, err := time.Parse("2006-01-02", from); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_DATE", "from must be YYYY-MM-DD")
		return
	}
	if _, err := time.Parse("2006-01-02", to); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_DATE", "to must be YYYY-MM-DD")
		return
	}
	if from > to {
		writeError(w, r, http.StatusBadRequest, "INVALID_DATE_RANGE", "from must not be after to")
		return
	}
	var income, expense int64
	err := a.DB.QueryRow(r.Context(), `SELECT COALESCE(SUM(amount_minor) FILTER(WHERE entry_type='income'),0),COALESCE(SUM(amount_minor) FILTER(WHERE entry_type='expense'),0) FROM financial_entries WHERE owner_id=$1 AND deleted_at IS NULL AND occurred_on BETWEEN $2::date AND $3::date AND currency='CNY'`, user.ID, from, to).Scan(&income, &expense)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"from": from, "to": to, "timezone": "UTC", "currency": "CNY", "income": formatAmountMinor(income), "expense": formatAmountMinor(expense), "balance": formatAmountMinor(income - expense)})
}

func (a *API) listBills(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	rows, err := a.DB.Query(r.Context(), `
		SELECT b.id,b.case_id,b.client_id,b.bill_number,b.status,b.currency,b.issued_on,b.due_on,coalesce(b.notes,''),
		COALESCE((SELECT SUM(amount_minor) FROM bill_items WHERE bill_id=b.id),0),
		COALESCE((SELECT SUM(amount_minor) FROM bill_payments WHERE bill_id=b.id),0),
		(SELECT COUNT(*) FROM bill_items WHERE bill_id=b.id),
		(SELECT COUNT(*) FROM bill_payments WHERE bill_id=b.id)
		FROM bills b WHERE b.owner_id=$1 ORDER BY b.created_at DESC LIMIT 200`, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id uuid.UUID
		var caseID, clientID *uuid.UUID
		var number, status, currency, notes string
		var issued, due *time.Time
		var total, paid, itemCount, paymentCount int64
		if err := rows.Scan(&id, &caseID, &clientID, &number, &status, &currency, &issued, &due, &notes, &total, &paid, &itemCount, &paymentCount); err != nil {
			writeServerError(w, r, err)
			return
		}
		items = append(items, billSummaryMap(id, caseID, clientID, number, status, currency, issued, due, notes, total, paid, itemCount, paymentCount))
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *API) createBill(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	var input billInput
	if err := decodeJSON(r, &input); err != nil || input.BillNumber == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "billNumber is required")
		return
	}
	input.BillNumber = strings.TrimSpace(input.BillNumber)
	if input.BillNumber == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "billNumber is required")
		return
	}
	initialStatus := "draft"
	if input.Status != "" {
		if input.Status != "draft" && input.Status != "issued" {
			writeError(w, r, http.StatusBadRequest, "INVALID_BILL_STATUS", "new bill status must be draft or issued")
			return
		}
		initialStatus = input.Status
	}
	if input.Currency == "" {
		input.Currency = "CNY"
	}
	input.Currency = strings.ToUpper(strings.TrimSpace(input.Currency))
	if !validCurrency(input.Currency) {
		writeError(w, r, http.StatusBadRequest, "INVALID_CURRENCY", "currency must be a three-letter code")
		return
	}
	issuedOn, err := parseOptionalDate(input.IssuedOn)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_DATE", "issuedOn must be YYYY-MM-DD")
		return
	}
	dueOn, err := parseOptionalDate(input.DueOn)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_DATE", "dueOn must be YYYY-MM-DD")
		return
	}
	if input.CaseID != nil {
		owner, e := a.isCaseOwner(r.Context(), user.ID, *input.CaseID)
		if e != nil {
			writeServerError(w, r, e)
			return
		}
		if !owner {
			writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "case not found")
			return
		}
	}
	if input.ClientID != nil && !a.clientOwnedBy(r, user.ID, *input.ClientID) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "client not found")
		return
	}
	var id uuid.UUID
	err = a.DB.QueryRow(r.Context(), `INSERT INTO bills(owner_id,case_id,client_id,bill_number,currency,issued_on,due_on,notes,status) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9) RETURNING id`, user.ID, input.CaseID, input.ClientID, input.BillNumber, input.Currency, issuedOn, dueOn, nullableString(input.Notes), initialStatus).Scan(&id)
	if err != nil {
		if strings.Contains(err.Error(), "bills_owner_id_bill_number_key") {
			writeError(w, r, http.StatusConflict, "BILL_NUMBER_EXISTS", "billNumber already exists")
			return
		}
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "create", "bill", &id, nil)
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "status": initialStatus, "currency": input.Currency})
}

func (a *API) getBill(w http.ResponseWriter, r *http.Request) {
	billID, err := parseBillID(r)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid bill id")
		return
	}
	user, _ := currentUser(r.Context())
	item, err := a.loadBill(r.Context(), billID, user.ID)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "bill not found")
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (a *API) updateBill(w http.ResponseWriter, r *http.Request) {
	billID, err := parseBillID(r)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid bill id")
		return
	}
	user, _ := currentUser(r.Context())
	var input billInput
	if err := decodeJSON(r, &input); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "invalid bill body")
		return
	}
	if input.Currency != "" {
		input.Currency = strings.ToUpper(strings.TrimSpace(input.Currency))
		if !validCurrency(input.Currency) {
			writeError(w, r, http.StatusBadRequest, "INVALID_CURRENCY", "currency must be a three-letter code")
			return
		}
	}
	issuedOn, err := parseOptionalDate(input.IssuedOn)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_DATE", "issuedOn must be YYYY-MM-DD")
		return
	}
	dueOn, err := parseOptionalDate(input.DueOn)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_DATE", "dueOn must be YYYY-MM-DD")
		return
	}
	if input.Status != "" && input.Status != "draft" && input.Status != "issued" && input.Status != "void" {
		writeError(w, r, http.StatusBadRequest, "INVALID_BILL_STATUS", "status must be draft, issued or void")
		return
	}
	tx, err := a.DB.Begin(r.Context())
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	var currentStatus string
	var currentOwner uuid.UUID
	if err := tx.QueryRow(r.Context(), `SELECT owner_id,status FROM bills WHERE id=$1 FOR UPDATE`, billID).Scan(&currentOwner, &currentStatus); err != nil || currentOwner != user.ID {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "bill not found")
		return
	}
	if currentStatus == "void" && input.Status != "" && input.Status != "void" {
		writeError(w, r, http.StatusConflict, "BILL_VOID", "a void bill cannot be reopened")
		return
	}
	if input.Status == "draft" && currentStatus != "draft" {
		writeError(w, r, http.StatusConflict, "BILL_NOT_DRAFT", "only a draft bill can remain or return to draft")
		return
	}
	if currentStatus == "paid" && input.Status == "void" {
		writeError(w, r, http.StatusConflict, "BILL_PAID", "a paid bill cannot be voided")
		return
	}
	if input.CaseID != nil && !a.isCaseOwnerOrNotFound(w, r, user.ID, *input.CaseID) {
		return
	}
	if input.ClientID != nil && !a.clientOwnedBy(r, user.ID, *input.ClientID) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "client not found")
		return
	}
	_, err = tx.Exec(r.Context(), `UPDATE bills SET case_id=CASE WHEN $1::uuid IS NOT NULL THEN $1 ELSE case_id END,client_id=CASE WHEN $2::uuid IS NOT NULL THEN $2 ELSE client_id END,bill_number=COALESCE(NULLIF($3,''),bill_number),currency=COALESCE(NULLIF($4,''),currency),issued_on=CASE WHEN $5::date IS NOT NULL THEN $5 ELSE issued_on END,due_on=CASE WHEN $6::date IS NOT NULL THEN $6 ELSE due_on END,notes=CASE WHEN $7::text IS NOT NULL THEN $7 ELSE notes END,status=COALESCE(NULLIF($8,''),status),updated_at=now() WHERE id=$9 AND owner_id=$10`, input.CaseID, input.ClientID, strings.TrimSpace(input.BillNumber), input.Currency, issuedOn, dueOn, nullableString(input.Notes), input.Status, billID, user.ID)
	if err != nil {
		if strings.Contains(err.Error(), "bills_owner_id_bill_number_key") {
			writeError(w, r, http.StatusConflict, "BILL_NUMBER_EXISTS", "billNumber already exists")
			return
		}
		writeServerError(w, r, err)
		return
	}
	if err := a.refreshBillStatus(r.Context(), tx, billID); err != nil {
		writeServerError(w, r, err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "update", "bill", &billID, map[string]any{"status": input.Status})
	item, err := a.loadBill(r.Context(), billID, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (a *API) listBillItems(w http.ResponseWriter, r *http.Request) {
	billID, err := parseBillID(r)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid bill id")
		return
	}
	user, _ := currentUser(r.Context())
	if !a.billOwnedBy(r.Context(), billID, user.ID) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "bill not found")
		return
	}
	items, err := a.queryBillItems(r.Context(), billID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *API) createBillItem(w http.ResponseWriter, r *http.Request) {
	billID, err := parseBillID(r)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid bill id")
		return
	}
	user, _ := currentUser(r.Context())
	var input billItemInput
	if err := decodeJSON(r, &input); err != nil || strings.TrimSpace(input.Description) == "" || input.Quantity == "" || input.UnitAmount == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "description, quantity and unitAmount are required")
		return
	}
	quantity, err := parseQuantityMinor(input.Quantity)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_QUANTITY", err.Error())
		return
	}
	unitAmount, err := parseAmountMinor(input.UnitAmount)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_AMOUNT", err.Error())
		return
	}
	amount, err := multiplyMinor(quantity, unitAmount)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "AMOUNT_TOO_LARGE", err.Error())
		return
	}
	var itemID uuid.UUID
	tx, err := a.DB.Begin(r.Context())
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	if err := lockBillForUpdate(r.Context(), tx, billID, user.ID, true); err != nil {
		writeBillMutationError(w, r, err)
		return
	}
	if err := tx.QueryRow(r.Context(), `INSERT INTO bill_items(bill_id,description,quantity_minor,unit_amount_minor,amount_minor) VALUES($1,$2,$3,$4,$5) RETURNING id`, billID, strings.TrimSpace(input.Description), quantity, unitAmount, amount).Scan(&itemID); err != nil {
		writeServerError(w, r, err)
		return
	}
	if err := a.refreshBillStatus(r.Context(), tx, billID); err != nil {
		writeServerError(w, r, err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "create", "bill_item", &itemID, map[string]any{"bill_id": billID})
	writeJSON(w, http.StatusCreated, map[string]any{"id": itemID, "billId": billID, "quantity": formatQuantityMinor(quantity), "unitAmount": formatAmountMinor(unitAmount), "amount": formatAmountMinor(amount)})
}

func (a *API) updateBillItem(w http.ResponseWriter, r *http.Request) {
	billID, itemID, err := parseBillAndChildID(r, "itemID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid bill or item id")
		return
	}
	user, _ := currentUser(r.Context())
	var input billItemInput
	if err := decodeJSON(r, &input); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "invalid bill item body")
		return
	}
	var quantity any
	var unitAmount any
	if input.Quantity != "" {
		value, parseErr := parseQuantityMinor(input.Quantity)
		if parseErr != nil {
			writeError(w, r, http.StatusBadRequest, "INVALID_QUANTITY", parseErr.Error())
			return
		}
		quantity = value
	}
	if input.UnitAmount != "" {
		value, parseErr := parseAmountMinor(input.UnitAmount)
		if parseErr != nil {
			writeError(w, r, http.StatusBadRequest, "INVALID_AMOUNT", parseErr.Error())
			return
		}
		unitAmount = value
	}
	tx, err := a.DB.Begin(r.Context())
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	if err := lockBillForUpdate(r.Context(), tx, billID, user.ID, true); err != nil {
		writeBillMutationError(w, r, err)
		return
	}
	var currentQuantity, currentUnitAmount int64
	if err := tx.QueryRow(r.Context(), `SELECT i.quantity_minor,i.unit_amount_minor FROM bill_items i WHERE i.id=$1 AND i.bill_id=$2`, itemID, billID).Scan(&currentQuantity, &currentUnitAmount); err != nil {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "bill item not found")
		return
	}
	if quantity == nil {
		quantity = currentQuantity
	}
	if unitAmount == nil {
		unitAmount = currentUnitAmount
	}
	newQuantity := quantity.(int64)
	newUnitAmount := unitAmount.(int64)
	amount, err := multiplyMinor(newQuantity, newUnitAmount)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "AMOUNT_TOO_LARGE", err.Error())
		return
	}
	result, err := tx.Exec(r.Context(), `UPDATE bill_items SET description=COALESCE(NULLIF($1,''),description),quantity_minor=$2,unit_amount_minor=$3,amount_minor=$4 WHERE id=$5 AND bill_id=$6`, strings.TrimSpace(input.Description), newQuantity, newUnitAmount, amount, itemID, billID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if result.RowsAffected() == 0 {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "bill item not found")
		return
	}
	if err := a.refreshBillStatus(r.Context(), tx, billID); err != nil {
		writeServerError(w, r, err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "update", "bill_item", &itemID, map[string]any{"bill_id": billID})
	writeJSON(w, http.StatusOK, map[string]any{"id": itemID, "billId": billID, "quantity": formatQuantityMinor(newQuantity), "unitAmount": formatAmountMinor(newUnitAmount), "amount": formatAmountMinor(amount)})
}

func (a *API) deleteBillItem(w http.ResponseWriter, r *http.Request) {
	billID, itemID, err := parseBillAndChildID(r, "itemID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid bill or item id")
		return
	}
	user, _ := currentUser(r.Context())
	tx, err := a.DB.Begin(r.Context())
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	if err := lockBillForUpdate(r.Context(), tx, billID, user.ID, true); err != nil {
		writeBillMutationError(w, r, err)
		return
	}
	result, err := tx.Exec(r.Context(), `DELETE FROM bill_items WHERE id=$1 AND bill_id=$2`, itemID, billID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if result.RowsAffected() == 0 {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "bill item not found")
		return
	}
	if err := a.refreshBillStatus(r.Context(), tx, billID); err != nil {
		writeServerError(w, r, err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "delete", "bill_item", &itemID, map[string]any{"bill_id": billID})
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) listBillPayments(w http.ResponseWriter, r *http.Request) {
	billID, err := parseBillID(r)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid bill id")
		return
	}
	user, _ := currentUser(r.Context())
	if !a.billOwnedBy(r.Context(), billID, user.ID) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "bill not found")
		return
	}
	items, err := a.queryBillPayments(r.Context(), billID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *API) createBillPayment(w http.ResponseWriter, r *http.Request) {
	billID, err := parseBillID(r)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid bill id")
		return
	}
	user, _ := currentUser(r.Context())
	var input billPaymentInput
	if err := decodeJSON(r, &input); err != nil || input.Amount == "" || input.PaidOn == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "amount and paidOn are required")
		return
	}
	amount, err := parseAmountMinor(input.Amount)
	if err != nil || amount <= 0 {
		if err == nil {
			err = fmt.Errorf("payment amount must be greater than zero")
		}
		writeError(w, r, http.StatusBadRequest, "INVALID_AMOUNT", err.Error())
		return
	}
	paidOn, err := time.Parse("2006-01-02", input.PaidOn)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_DATE", "paidOn must be YYYY-MM-DD")
		return
	}
	tx, err := a.DB.Begin(r.Context())
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	if err := lockBillForUpdate(r.Context(), tx, billID, user.ID, false); err != nil {
		writeBillMutationError(w, r, err)
		return
	}
	var totalAmount, paidAmount int64
	if err := tx.QueryRow(r.Context(), `SELECT COALESCE((SELECT SUM(amount_minor) FROM bill_items WHERE bill_id=$1),0),COALESCE((SELECT SUM(amount_minor) FROM bill_payments WHERE bill_id=$1),0)`, billID).Scan(&totalAmount, &paidAmount); err != nil {
		writeServerError(w, r, err)
		return
	}
	if totalAmount <= 0 {
		writeError(w, r, http.StatusConflict, "BILL_EMPTY", "a bill needs at least one positive item before payment")
		return
	}
	if amount > totalAmount-paidAmount {
		writeError(w, r, http.StatusConflict, "PAYMENT_EXCEEDS_BALANCE", "payment exceeds the outstanding bill balance")
		return
	}
	var paymentID uuid.UUID
	if err := tx.QueryRow(r.Context(), `INSERT INTO bill_payments(bill_id,amount_minor,paid_on,note) VALUES($1,$2,$3,$4) RETURNING id`, billID, amount, paidOn, nullableString(input.Note)).Scan(&paymentID); err != nil {
		writeServerError(w, r, err)
		return
	}
	if err := a.refreshBillStatus(r.Context(), tx, billID); err != nil {
		writeServerError(w, r, err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "create", "bill_payment", &paymentID, map[string]any{"bill_id": billID, "amount": formatAmountMinor(amount)})
	writeJSON(w, http.StatusCreated, map[string]any{"id": paymentID, "billId": billID, "amount": formatAmountMinor(amount), "paidOn": input.PaidOn})
}

func (a *API) deleteBillPayment(w http.ResponseWriter, r *http.Request) {
	billID, paymentID, err := parseBillAndChildID(r, "paymentID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid bill or payment id")
		return
	}
	user, _ := currentUser(r.Context())
	tx, err := a.DB.Begin(r.Context())
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	if err := lockBillForUpdate(r.Context(), tx, billID, user.ID, false); err != nil {
		writeBillMutationError(w, r, err)
		return
	}
	result, err := tx.Exec(r.Context(), `DELETE FROM bill_payments WHERE id=$1 AND bill_id=$2`, paymentID, billID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if result.RowsAffected() == 0 {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "bill payment not found")
		return
	}
	if err := a.refreshBillStatus(r.Context(), tx, billID); err != nil {
		writeServerError(w, r, err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "delete", "bill_payment", &paymentID, map[string]any{"bill_id": billID})
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) loadBill(ctx context.Context, billID, ownerID uuid.UUID) (map[string]any, error) {
	var caseID, clientID *uuid.UUID
	var number, status, currency, notes string
	var issued, due *time.Time
	var total, paid int64
	var itemCount, paymentCount int64
	err := a.DB.QueryRow(ctx, `
		SELECT b.case_id,b.client_id,b.bill_number,b.status,b.currency,b.issued_on,b.due_on,coalesce(b.notes,''),
		COALESCE((SELECT SUM(amount_minor) FROM bill_items WHERE bill_id=b.id),0),
		COALESCE((SELECT SUM(amount_minor) FROM bill_payments WHERE bill_id=b.id),0),
		(SELECT COUNT(*) FROM bill_items WHERE bill_id=b.id),
		(SELECT COUNT(*) FROM bill_payments WHERE bill_id=b.id)
		FROM bills b WHERE b.id=$1 AND b.owner_id=$2`, billID, ownerID).Scan(&caseID, &clientID, &number, &status, &currency, &issued, &due, &notes, &total, &paid, &itemCount, &paymentCount)
	if err != nil {
		return nil, err
	}
	items, err := a.queryBillItems(ctx, billID)
	if err != nil {
		return nil, err
	}
	payments, err := a.queryBillPayments(ctx, billID)
	if err != nil {
		return nil, err
	}
	result := billSummaryMap(billID, caseID, clientID, number, status, currency, issued, due, notes, total, paid, itemCount, paymentCount)
	result["items"] = items
	result["payments"] = payments
	return result, nil
}

func (a *API) queryBillItems(ctx context.Context, billID uuid.UUID) ([]map[string]any, error) {
	rows, err := a.DB.Query(ctx, `SELECT id,description,quantity_minor,unit_amount_minor,amount_minor,created_at FROM bill_items WHERE bill_id=$1 ORDER BY created_at,id`, billID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id uuid.UUID
		var description string
		var quantity, unitAmount, amount int64
		var created time.Time
		if err := rows.Scan(&id, &description, &quantity, &unitAmount, &amount, &created); err != nil {
			return nil, err
		}
		items = append(items, map[string]any{"id": id, "billId": billID, "description": description, "quantity": formatQuantityMinor(quantity), "unitAmount": formatAmountMinor(unitAmount), "amount": formatAmountMinor(amount), "createdAt": created})
	}
	return items, rows.Err()
}

func (a *API) queryBillPayments(ctx context.Context, billID uuid.UUID) ([]map[string]any, error) {
	rows, err := a.DB.Query(ctx, `SELECT id,amount_minor,paid_on,coalesce(note,''),created_at FROM bill_payments WHERE bill_id=$1 ORDER BY paid_on,created_at,id`, billID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id uuid.UUID
		var amount int64
		var paidOn time.Time
		var note string
		var created time.Time
		if err := rows.Scan(&id, &amount, &paidOn, &note, &created); err != nil {
			return nil, err
		}
		items = append(items, map[string]any{"id": id, "billId": billID, "amount": formatAmountMinor(amount), "paidOn": paidOn.Format("2006-01-02"), "note": note, "createdAt": created})
	}
	return items, rows.Err()
}

func (a *API) refreshBillStatus(ctx context.Context, executor billExecutor, billID uuid.UUID) error {
	_, err := executor.Exec(ctx, `
		UPDATE bills b SET status=CASE
			WHEN b.status='void' THEN 'void'
			WHEN COALESCE((SELECT SUM(amount_minor) FROM bill_items WHERE bill_id=b.id),0)>0
			 AND COALESCE((SELECT SUM(amount_minor) FROM bill_payments WHERE bill_id=b.id),0)>=COALESCE((SELECT SUM(amount_minor) FROM bill_items WHERE bill_id=b.id),0) THEN 'paid'
			WHEN b.status='draft' THEN 'draft'
			ELSE 'issued'
		END, updated_at=now() WHERE b.id=$1`, billID)
	return err
}

func lockBillForUpdate(ctx context.Context, executor billExecutor, billID, ownerID uuid.UUID, disallowPaid bool) error {
	var status string
	if err := executor.QueryRow(ctx, `SELECT status FROM bills WHERE id=$1 AND owner_id=$2 FOR UPDATE`, billID, ownerID).Scan(&status); err != nil {
		return err
	}
	if status == "void" {
		return fmt.Errorf("bill is void")
	}
	if disallowPaid && status == "paid" {
		return fmt.Errorf("bill is paid")
	}
	return nil
}

func (a *API) billOwnedBy(ctx context.Context, billID, ownerID uuid.UUID) bool {
	var exists bool
	err := a.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM bills WHERE id=$1 AND owner_id=$2)`, billID, ownerID).Scan(&exists)
	return err == nil && exists
}

func (a *API) isCaseOwnerOrNotFound(w http.ResponseWriter, r *http.Request, userID, caseID uuid.UUID) bool {
	if ok, err := a.isCaseOwner(r.Context(), userID, caseID); err != nil {
		writeServerError(w, r, err)
		return false
	} else if !ok {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "case not found")
		return false
	}
	return true
}

func writeBillMutationError(w http.ResponseWriter, r *http.Request, err error) {
	if strings.Contains(err.Error(), "bill is void") {
		writeError(w, r, http.StatusConflict, "BILL_VOID", err.Error())
		return
	}
	if strings.Contains(err.Error(), "bill is paid") {
		writeError(w, r, http.StatusConflict, "BILL_PAID", err.Error())
		return
	}
	writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "bill not found")
}

func parseBillID(r *http.Request) (uuid.UUID, error) {
	return uuid.Parse(chi.URLParam(r, "billID"))
}

func parseBillAndChildID(r *http.Request, childName string) (uuid.UUID, uuid.UUID, error) {
	billID, err := parseBillID(r)
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	childID, err := uuid.Parse(chi.URLParam(r, childName))
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	return billID, childID, nil
}

func billSummaryMap(id uuid.UUID, caseID, clientID *uuid.UUID, number, status, currency string, issued, due *time.Time, notes string, total, paid, itemCount, paymentCount int64) map[string]any {
	return map[string]any{
		"id": id, "caseId": caseID, "clientId": clientID, "billNumber": number, "status": status, "currency": currency,
		"issuedOn": formatOptionalDate(issued), "dueOn": formatOptionalDate(due), "notes": notes,
		"totalAmount": formatAmountMinor(total), "paidAmount": formatAmountMinor(paid), "outstandingAmount": formatAmountMinor(maxInt64(total-paid, 0)),
		"itemCount": itemCount, "paymentCount": paymentCount,
	}
}

func parseOptionalDate(value string) (any, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	parsed, err := time.Parse("2006-01-02", strings.TrimSpace(value))
	if err != nil {
		return nil, err
	}
	return parsed, nil
}

func formatOptionalDate(value *time.Time) any {
	if value == nil {
		return nil
	}
	return value.Format("2006-01-02")
}

func parseQuantityMinor(value string) (int64, error) {
	return parseDecimalMinor(value, false)
}

func parseDecimalMinor(value string, allowNegative bool) (int64, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, fmt.Errorf("value is required")
	}
	negative := strings.HasPrefix(value, "-")
	if negative {
		if !allowNegative {
			return 0, fmt.Errorf("value cannot be negative")
		}
		value = value[1:]
	}
	if strings.HasPrefix(value, "+") {
		value = value[1:]
	}
	if value == "" {
		return 0, fmt.Errorf("invalid decimal value")
	}
	parts := strings.Split(value, ".")
	if len(parts) > 2 || (len(parts) == 2 && len(parts[1]) > 2) || value == "." {
		return 0, fmt.Errorf("value supports at most two decimals")
	}
	whole, fraction := parts[0], ""
	if len(parts) == 2 {
		fraction = parts[1]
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
	result := wholeValue*100 + fractionValue
	if negative {
		return -result, nil
	}
	return result, nil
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

func parseAmountMinor(value string) (int64, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, fmt.Errorf("amount is required")
	}
	if strings.HasPrefix(value, "-") {
		return 0, fmt.Errorf("amount cannot be negative")
	}
	return parseDecimalMinor(value, false)
}

func multiplyMinor(quantityMinor, unitAmountMinor int64) (int64, error) {
	if quantityMinor <= 0 || unitAmountMinor < 0 {
		return 0, fmt.Errorf("quantity must be greater than zero and unit amount cannot be negative")
	}
	if unitAmountMinor != 0 && quantityMinor > (1<<62)/unitAmountMinor {
		return 0, fmt.Errorf("amount is too large")
	}
	product := quantityMinor * unitAmountMinor
	if product%100 >= 50 {
		product += 100 - product%100
	} else {
		product -= product % 100
	}
	return product / 100, nil
}

func formatQuantityMinor(value int64) string {
	return fmt.Sprintf("%d.%02d", value/100, value%100)
}

func asciiLetters(value string) bool {
	for _, character := range value {
		if character < 'A' || character > 'Z' {
			return false
		}
	}
	return true
}

func validCurrency(value string) bool {
	return len(value) == 3 && asciiLetters(value)
}

func maxInt64(left, right int64) int64 {
	if left > right {
		return left
	}
	return right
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
