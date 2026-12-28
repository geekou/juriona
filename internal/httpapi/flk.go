package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	flkBaseURL  = "https://flk.npc.gov.cn"
	flkFileHost = "flkoss.obs-bj2.cucloud.cn"
)

var flkVersionID = regexp.MustCompile(`^[0-9a-fA-F]{32}$`)

type flkMetadata struct {
	ID         string      `json:"bbbs"`
	Title      string      `json:"title"`
	Category   string      `json:"flxz"`
	Authority  string      `json:"zdjgName"`
	Published  string      `json:"gbrq"`
	Effective  string      `json:"sxrq"`
	Status     json.Number `json:"sxx"`
	TitleParts []struct {
		Value string `json:"value"`
	} `json:"titleHightLightList"`
}

type flkResponse struct {
	Code  int             `json:"code"`
	Total *int            `json:"total"`
	Rows  []flkMetadata   `json:"rows"`
	Data  json.RawMessage `json:"data"`
}

type flkCatalogPage struct {
	Query    string `json:"q"`
	Page     int    `json:"page"`
	PageSize int    `json:"pageSize"`
}

const maxFLKCatalogPage = 10000

func (input *flkCatalogPage) valid() bool {
	input.Query = strings.TrimSpace(input.Query)
	if input.Page == 0 {
		input.Page = 1
	}
	if input.PageSize == 0 {
		input.PageSize = 20
	}
	return input.Page > 0 && input.Page <= maxFLKCatalogPage && input.PageSize > 0 && input.PageSize <= 100 && len(input.Query) <= 400
}

func (a *API) flkClient() *http.Client {
	client := externalHTTPClient(45 * time.Second)
	if a.flkTransport != nil {
		client.Transport = a.flkTransport
	}
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return client
}

func readFLK(ctx context.Context, client *http.Client, method, path string, body io.Reader) (flkResponse, error) {
	req, err := http.NewRequestWithContext(ctx, method, flkBaseURL+path, body)
	if err != nil {
		return flkResponse{}, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := client.Do(req)
	if err != nil {
		return flkResponse{}, fmt.Errorf("could not reach FLK")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return flkResponse{}, fmt.Errorf("FLK returned HTTP %d", res.StatusCode)
	}
	const maxJSON = 4 << 20
	data, err := io.ReadAll(io.LimitReader(res.Body, maxJSON+1))
	var response flkResponse
	if err != nil || len(data) > maxJSON || json.Unmarshal(data, &response) != nil || response.Code != 200 {
		return flkResponse{}, fmt.Errorf("invalid FLK response")
	}
	return response, nil
}

func (m flkMetadata) sourceURL() string {
	return flkBaseURL + "/detail?" + url.Values{"id": {m.ID}, "title": {m.Title}}.Encode()
}

func (m flkMetadata) validity() string {
	switch m.Status.String() {
	case "1":
		return "repealed"
	case "2":
		return "amended"
	case "3":
		return "in_force"
	case "4":
		return "not_yet_effective"
	default:
		return "unknown"
	}
}

func (m *flkMetadata) normalize() error {
	if !flkVersionID.MatchString(m.ID) {
		return fmt.Errorf("invalid FLK version ID")
	}
	if len(m.TitleParts) > 0 {
		var title strings.Builder
		for _, part := range m.TitleParts {
			title.WriteString(part.Value)
		}
		m.Title = title.String()
	}
	m.Title = strings.TrimSpace(html.UnescapeString(m.Title))
	if m.Title == "" {
		return fmt.Errorf("missing FLK title")
	}
	return nil
}

func (a *API) syncLegalCatalog(w http.ResponseWriter, r *http.Request) {
	if !a.Config.FLKEnabled {
		writeError(w, r, http.StatusServiceUnavailable, "FLK_DISABLED", "FLK access is disabled")
		return
	}
	var input flkCatalogPage
	if err := decodeJSON(r, &input); err != nil || !input.valid() {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "invalid FLK catalog query or pagination")
		return
	}
	ctx := r.Context()
	client := a.flkClient()
	defer client.CloseIdleConnections()
	result, err := fetchFLKCatalogPage(ctx, client, input)
	if err != nil {
		writeError(w, r, http.StatusBadGateway, "FLK_CATALOG_FAILED", "could not read the official catalog page")
		return
	}
	tx, err := a.DB.Begin(ctx)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(ctx)
	if err := importFLKCatalogPage(ctx, tx, result.Rows); err != nil {
		writeServerError(w, r, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeServerError(w, r, err)
		return
	}
	user, _ := currentUser(ctx)
	a.audit(ctx, &user.ID, "sync", "legal_catalog", nil, map[string]any{"page": input.Page, "count": len(result.Rows)})
	writeJSON(w, http.StatusOK, map[string]any{"page": input.Page, "pageSize": input.PageSize, "synced": len(result.Rows), "total": *result.Total, "hasMore": input.Page*input.PageSize < *result.Total})
}

func fetchFLKCatalogPage(ctx context.Context, client *http.Client, input flkCatalogPage) (flkResponse, error) {
	query := map[string]any{
		"searchRange": 1, "searchContent": input.Query, "searchType": 2,
		"sxx": []int{}, "sxrq": []string{}, "gbrq": []string{}, "gbrqYear": []string{},
		"flfgCodeId": []int{}, "zdjgCodeId": []int{}, "xgzlSearch": false,
		"pageNum": input.Page, "pageSize": input.PageSize,
	}
	result, err := readFLK(ctx, client, http.MethodPost, "/law-search/search/list", bytes.NewReader(mustJSON(query)))
	if err != nil {
		return result, err
	}
	if result.Total == nil || *result.Total < 0 || len(result.Rows) > input.PageSize || (len(result.Rows) == 0 && (input.Page-1)*input.PageSize < *result.Total) {
		return result, fmt.Errorf("invalid FLK catalog page")
	}
	for i := range result.Rows {
		if err := result.Rows[i].normalize(); err != nil {
			return result, err
		}
	}
	return result, nil
}

func importFLKCatalogPage(ctx context.Context, tx pgx.Tx, rows []flkMetadata) error {
	// Concurrent imports acquire the document rows in the same order.
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	for _, law := range rows {
		if err := upsertFLKDocument(ctx, tx, law); err != nil {
			return err
		}
	}
	return nil
}

const flkCatalogPageIntervalSeconds = 3

type flkCatalogBatch struct {
	flkCatalogPage
	MaxPages    int  `json:"maxPages"`
	NextPage    int  `json:"nextPage"`
	PagesSynced int  `json:"pagesSynced"`
	Synced      int  `json:"synced"`
	Total       *int `json:"total,omitempty"`
	HasMore     bool `json:"hasMore"`
}

type flkCatalogSyncJob struct {
	JobID          uuid.UUID       `json:"jobId"`
	Status         string          `json:"status"`
	Progress       flkCatalogBatch `json:"progress"`
	LastSyncedPage *int            `json:"lastSyncedPage"`
	CanResume      bool            `json:"canResume"`
	ErrorMessage   string          `json:"errorMessage"`
	CreatedAt      time.Time       `json:"createdAt"`
	CompletedAt    *time.Time      `json:"completedAt"`
}

func (a *API) legalCatalogSyncStatus(w http.ResponseWriter, r *http.Request) {
	var localTotal int64
	var jobID *uuid.UUID
	var createdAt *time.Time
	var job flkCatalogSyncJob
	var payload []byte
	err := a.DB.QueryRow(r.Context(), `
		SELECT catalog.total,j.id,coalesce(j.status,''),j.payload,coalesce(j.error_message,''),j.created_at,j.completed_at
		FROM (SELECT count(*) AS total FROM legal_documents WHERE flk_version_id IS NOT NULL) catalog
		LEFT JOIN LATERAL (
			SELECT id,status,payload,error_message,created_at,completed_at
			FROM jobs WHERE kind='legal_catalog' ORDER BY created_at DESC,id DESC LIMIT 1
		) j ON true`).Scan(&localTotal, &jobID, &job.Status, &payload, &job.ErrorMessage, &createdAt, &job.CompletedAt)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	var latest *flkCatalogSyncJob
	if jobID != nil {
		if err := json.Unmarshal(payload, &job.Progress); err != nil {
			writeServerError(w, r, err)
			return
		}
		job.JobID = *jobID
		job.CreatedAt = createdAt.UTC()
		if job.Progress.PagesSynced > 0 {
			lastPage := job.Progress.NextPage - 1
			job.LastSyncedPage = &lastPage
		}
		job.CanResume = (job.Status == "failed" || job.Status == "completed") && job.Progress.HasMore &&
			job.Progress.NextPage >= 1 && job.Progress.NextPage <= maxFLKCatalogPage
		latest = &job
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"localTotal": localTotal, "latestJob": latest})
}

func (a *API) queueLegalCatalogBatch(w http.ResponseWriter, r *http.Request) {
	if !a.Config.FLKEnabled {
		writeError(w, r, http.StatusServiceUnavailable, "FLK_DISABLED", "FLK access is disabled")
		return
	}
	var input struct {
		flkCatalogPage
		MaxPages int `json:"maxPages"`
	}
	input.PageSize = 100
	if err := decodeJSON(r, &input); err != nil || !input.valid() || input.MaxPages < 0 || input.MaxPages > maxFLKCatalogPage-input.Page+1 {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "invalid FLK catalog query or page range")
		return
	}
	batch := flkCatalogBatch{flkCatalogPage: input.flkCatalogPage, MaxPages: input.MaxPages, NextPage: input.Page, HasMore: true}
	ctx := r.Context()
	user, _ := currentUser(ctx)
	var jobID uuid.UUID
	err := a.DB.QueryRow(ctx, `INSERT INTO jobs(kind,owner_id,payload,available_at)
		VALUES('legal_catalog',$1,$2,(SELECT greatest(now(),max(completed_at)+$3::int*interval '1 second') FROM jobs WHERE kind='legal_catalog'))
		ON CONFLICT (kind) WHERE kind='legal_catalog' AND status IN ('queued','running') DO NOTHING RETURNING id`,
		user.ID, mustJSON(batch), flkCatalogPageIntervalSeconds).Scan(&jobID)
	if err == pgx.ErrNoRows {
		conflict := map[string]any{"code": "FLK_SYNC_IN_PROGRESS", "message": "another catalog sync was active when submitted"}
		err := a.DB.QueryRow(ctx, `SELECT id FROM jobs WHERE kind='legal_catalog' AND status IN ('queued','running')`).Scan(&jobID)
		if err == nil {
			conflict["jobId"] = jobID
		} else if err != pgx.ErrNoRows {
			writeServerError(w, r, err)
			return
		}
		writeJSON(w, http.StatusConflict, conflict)
		return
	}
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(ctx, &user.ID, "sync_batch", "legal_catalog", &jobID, nil)
	writeJSON(w, http.StatusAccepted, map[string]any{"jobId": jobID, "status": "queued", "progress": batch})
}

func (a *API) runLegalCatalogPage(ctx context.Context, jobID, leaseToken uuid.UUID, payload []byte) error {
	if !a.Config.FLKEnabled {
		return fmt.Errorf("FLK access is disabled")
	}
	var batch flkCatalogBatch
	if err := json.Unmarshal(payload, &batch); err != nil || batch.NextPage < batch.Page || batch.NextPage > maxFLKCatalogPage || !batch.flkCatalogPage.valid() {
		return fmt.Errorf("invalid catalog sync progress")
	}
	page := batch.flkCatalogPage
	page.Page = batch.NextPage
	client := a.flkClient()
	defer client.CloseIdleConnections()
	result, err := fetchFLKCatalogPage(ctx, client, page)
	if err != nil {
		return fmt.Errorf("FLK catalog page %d: %w", page.Page, err)
	}
	batch.NextPage++
	batch.PagesSynced++
	batch.Synced += len(result.Rows)
	batch.Total = result.Total
	batch.HasMore = page.Page*page.PageSize < *result.Total
	status := "queued"
	if !batch.HasMore || batch.NextPage > maxFLKCatalogPage || (batch.MaxPages > 0 && batch.PagesSynced >= batch.MaxPages) {
		status = "completed"
	}
	tx, err := a.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var locked uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT id FROM jobs WHERE id=$1 AND lease_token=$2 AND status='running' FOR UPDATE`, jobID, leaseToken).Scan(&locked); err != nil {
		return err
	}
	if err := importFLKCatalogPage(ctx, tx, result.Rows); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE jobs SET payload=$2,status=$3,available_at=now()+$4::int*interval '1 second',
		completed_at=CASE WHEN $3='completed' THEN now() END,lease_token=NULL,locked_at=NULL WHERE id=$1`,
		jobID, mustJSON(batch), status, flkCatalogPageIntervalSeconds); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func upsertFLKDocument(ctx context.Context, tx pgx.Tx, law flkMetadata) error {
	published, _ := parseDate(law.Published)
	effective, _ := parseDate(law.Effective)
	category := strings.TrimSpace(law.Category)
	if category == "" {
		category = "law"
	}
	_, err := tx.Exec(ctx, `INSERT INTO legal_documents(flk_version_id,title,document_type,issuing_authority,source_url,published_on,effective_on,validity_status,catalog_synced_at)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,now()) ON CONFLICT(flk_version_id) DO UPDATE SET
		title=EXCLUDED.title,document_type=EXCLUDED.document_type,issuing_authority=EXCLUDED.issuing_authority,
		source_url=EXCLUDED.source_url,published_on=coalesce(EXCLUDED.published_on,legal_documents.published_on),
		effective_on=coalesce(EXCLUDED.effective_on,legal_documents.effective_on),validity_status=EXCLUDED.validity_status,
		catalog_synced_at=now(),updated_at=now()`, law.ID, law.Title, category, nullableString(law.Authority), law.sourceURL(), published, effective, law.validity())
	return err
}
