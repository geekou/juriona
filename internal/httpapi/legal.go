package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func (a *API) listLegalDocuments(w http.ResponseWriter, r *http.Request) {
	params := r.URL.Query()
	query := strings.TrimSpace(params.Get("q"))
	documentTypeFilter := strings.TrimSpace(params.Get("documentType"))
	limit, offset := 200, 0
	if raw := params.Get("limit"); raw != "" {
		var err error
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > 200 {
			writeError(w, r, http.StatusBadRequest, "INVALID_PAGINATION", "limit must be between 1 and 200")
			return
		}
	}
	if raw := params.Get("offset"); raw != "" {
		var err error
		offset, err = strconv.Atoi(raw)
		if err != nil || offset < 0 || offset > 1000000 {
			writeError(w, r, http.StatusBadRequest, "INVALID_PAGINATION", "offset must be between 0 and 1000000")
			return
		}
	}
	rows, err := a.DB.Query(r.Context(), `
		WITH page AS (
			SELECT d.id,title,document_type,coalesce(issuing_authority,'') AS authority,
			       coalesce(document_number,'') AS number,coalesce(source_url,'') AS source_url,
			       published_on,effective_on,expired_on,validity_status,verification_status,flk_version_id,catalog_synced_at,
			       o.document_id IS NOT NULL AS original_ready
			FROM legal_documents d LEFT JOIN legal_originals o ON o.document_id=d.id
			WHERE ($2 = '' OR d.document_type = $2) AND ($1 = ''
				OR title ILIKE '%' || $1 || '%' OR document_number ILIKE '%' || $1 || '%'
				OR d.id IN (SELECT document_id FROM legal_articles WHERE content ILIKE '%' || $1 || '%' OR article_number ILIKE '%' || $1 || '%')
				OR d.id IN (SELECT document_id FROM legal_originals WHERE body_text ILIKE '%' || $1 || '%'))
			ORDER BY coalesce(effective_on,published_on) DESC NULLS LAST,title,d.id LIMIT $3 OFFSET $4
		)
		SELECT page.*,coalesce(matches.articles,'[]'),
		       CASE WHEN matches.articles IS NULL AND $1 <> '' AND o.body_text ILIKE '%' || $1 || '%'
		            THEN substring(o.body_text FROM greatest(1,strpos(lower(o.body_text),lower($1))-35) FOR 145) ELSE '' END
		FROM page LEFT JOIN legal_originals o ON o.document_id=page.id
		LEFT JOIN LATERAL (
			SELECT jsonb_agg(jsonb_build_object('articleId',id,'articleNumber',article_number,'snippet',snippet)
			                 ORDER BY position NULLS LAST,article_number,id) AS articles FROM (
				SELECT id,article_number,position,
				       substring(content FROM greatest(1,strpos(lower(content),lower($1))-35) FOR 145) AS snippet
				FROM legal_articles WHERE $1 <> '' AND document_id=page.id
				AND (content ILIKE '%' || $1 || '%' OR article_number ILIKE '%' || $1 || '%')
				ORDER BY position NULLS LAST,article_number,id LIMIT 3
			) hit
		) matches ON true
		ORDER BY coalesce(effective_on,published_on) DESC NULLS LAST,title,page.id`, query, documentTypeFilter, limit+1, offset)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id uuid.UUID
		var title, documentType, authority, number, sourceURL, validity, verification string
		var published, effective, expired *time.Time
		var catalogSyncedAt *time.Time
		var versionID *string
		var originalReady bool
		var matches json.RawMessage
		var bodySnippet string
		if err := rows.Scan(&id, &title, &documentType, &authority, &number, &sourceURL, &published, &effective, &expired, &validity, &verification, &versionID, &catalogSyncedAt, &originalReady, &matches, &bodySnippet); err != nil {
			writeServerError(w, r, err)
			return
		}
		items = append(items, map[string]any{"id": id, "title": title, "documentType": documentType, "issuingAuthority": authority, "documentNumber": number, "sourceUrl": sourceURL, "publishedOn": published, "effectiveOn": effective, "expiredOn": expired, "validityStatus": validity, "verificationStatus": verification, "sourceVersionId": versionID, "catalogSyncedAt": catalogSyncedAt, "originalReady": originalReady, "matchedArticles": matches, "bodySnippet": bodySnippet})
	}
	if err := rows.Err(); err != nil {
		writeServerError(w, r, err)
		return
	}
	hasMore := len(items) > limit
	if hasMore {
		items = items[:limit]
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "hasMore": hasMore})
}

func (a *API) getLegalDocument(w http.ResponseWriter, r *http.Request) {
	lawID, err := uuid.Parse(chi.URLParam(r, "lawID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid law id")
		return
	}
	var title, documentType, authority, number, sourceURL, validity, verification, summary string
	var published, effective, expired *time.Time
	var catalogSyncedAt *time.Time
	var versionID *string
	err = a.DB.QueryRow(r.Context(), `SELECT title,document_type,coalesce(issuing_authority,''),coalesce(document_number,''),coalesce(source_url,''),published_on,effective_on,expired_on,validity_status,verification_status,coalesce(summary,''),flk_version_id,catalog_synced_at FROM legal_documents WHERE id=$1`, lawID).Scan(&title, &documentType, &authority, &number, &sourceURL, &published, &effective, &expired, &validity, &verification, &summary, &versionID, &catalogSyncedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "legal document not found")
		return
	}
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	original, err := legalOriginalStatus(r.Context(), a.DB, lawID)
	if err == nil && versionID != nil && ((a.Config.FLKEnabled && original.Status == "not_downloaded") || original.IndexStatus == "pending") {
		user, _ := currentUser(r.Context())
		original, err = a.prepareLegalOriginal(r.Context(), user.ID, lawID, false)
	}
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	rows, err := a.DB.Query(r.Context(), `SELECT id,article_number,coalesce(heading,''),content FROM legal_articles WHERE document_id=$1 ORDER BY position NULLS LAST,article_number,id`, lawID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	articles := make([]map[string]any, 0)
	for rows.Next() {
		var id uuid.UUID
		var number, heading, content string
		if err := rows.Scan(&id, &number, &heading, &content); err != nil {
			writeServerError(w, r, err)
			return
		}
		articles = append(articles, map[string]any{"id": id, "articleNumber": number, "heading": heading, "content": content})
	}
	if err := rows.Err(); err != nil {
		writeServerError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"id": lawID, "title": title, "documentType": documentType, "issuingAuthority": authority, "documentNumber": number, "sourceUrl": sourceURL, "publishedOn": published, "effectiveOn": effective, "expiredOn": expired, "validityStatus": validity, "verificationStatus": verification, "summary": summary, "articles": articles, "sourceVersionId": versionID, "catalogSyncedAt": catalogSyncedAt, "original": original})
}

func (a *API) createCaseLawLink(w http.ResponseWriter, r *http.Request) {
	caseID, err := parseUUIDParam(r, "caseID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid case id")
		return
	}
	if !a.caseAccessOrNotFound(w, r, caseID) {
		return
	}
	user, _ := currentUser(r.Context())
	var input struct {
		LegalDocumentID uuid.UUID  `json:"legalDocumentId"`
		LegalArticleID  *uuid.UUID `json:"legalArticleId"`
		Reason          string     `json:"reason"`
	}
	if err := decodeJSON(r, &input); err != nil || input.LegalDocumentID == uuid.Nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "legalDocumentId is required")
		return
	}
	if input.LegalArticleID != nil {
		var belongs bool
		if err := a.DB.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM legal_articles WHERE id=$1 AND document_id=$2)`, *input.LegalArticleID, input.LegalDocumentID).Scan(&belongs); err != nil {
			writeServerError(w, r, err)
			return
		}
		if !belongs {
			writeError(w, r, http.StatusBadRequest, "INVALID_LEGAL_ARTICLE", "legalArticleId does not belong to legalDocumentId")
			return
		}
	}
	var legalDocumentExists bool
	if err := a.DB.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM legal_documents WHERE id=$1)`, input.LegalDocumentID).Scan(&legalDocumentExists); err != nil {
		writeServerError(w, r, err)
		return
	}
	if !legalDocumentExists {
		writeError(w, r, http.StatusNotFound, "LEGAL_DOCUMENT_NOT_FOUND", "legal document not found")
		return
	}
	var id uuid.UUID
	err = a.DB.QueryRow(r.Context(), `INSERT INTO case_legal_links(case_id,legal_document_id,legal_article_id,link_reason,linked_by) VALUES($1,$2,$3,$4,$5) RETURNING id`, caseID, input.LegalDocumentID, input.LegalArticleID, nullableString(input.Reason), user.ID).Scan(&id)
	if err != nil {
		if strings.Contains(err.Error(), "case_legal_links_case_id_legal_document_id_legal_article_id_key") {
			writeError(w, r, http.StatusConflict, "LEGAL_LINK_EXISTS", "legal link already exists")
			return
		}
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "create", "case_legal_link", &id, map[string]any{"case_id": caseID})
	writeJSON(w, http.StatusCreated, map[string]any{"id": id})
}

func (a *API) listCaseLawLinks(w http.ResponseWriter, r *http.Request) {
	caseID, err := parseUUIDParam(r, "caseID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid case id")
		return
	}
	if !a.caseAccessOrNotFound(w, r, caseID) {
		return
	}
	rows, err := a.DB.Query(r.Context(), `SELECT l.id,l.legal_document_id,l.legal_article_id,d.title,coalesce(l.link_reason,''),l.recommendation_source,l.verification_status,l.created_at FROM case_legal_links l JOIN legal_documents d ON d.id=l.legal_document_id WHERE l.case_id=$1 ORDER BY l.created_at DESC`, caseID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id, docID uuid.UUID
		var articleID *uuid.UUID
		var title, reason, source, verification string
		var created time.Time
		if err := rows.Scan(&id, &docID, &articleID, &title, &reason, &source, &verification, &created); err != nil {
			writeServerError(w, r, err)
			return
		}
		items = append(items, map[string]any{"id": id, "legalDocumentId": docID, "legalArticleId": articleID, "title": title, "reason": reason, "source": source, "verificationStatus": verification, "createdAt": created})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *API) listNews(w http.ResponseWriter, r *http.Request) {
	date := r.URL.Query().Get("date")
	if date != "" {
		if _, err := time.Parse("2006-01-02", date); err != nil {
			writeError(w, r, http.StatusBadRequest, "INVALID_DATE", "date must be YYYY-MM-DD")
			return
		}
	}
	query := `SELECT id,title,published_at,source_name,original_url,coalesce(summary,'') FROM news_items`
	args := []any{}
	if date != "" {
		query += ` WHERE published_at::date=$1::date`
		args = append(args, date)
	}
	query += ` ORDER BY published_at DESC LIMIT 200`
	rows, err := a.DB.Query(r.Context(), query, args...)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id uuid.UUID
		var title, source, url, summary string
		var published time.Time
		if err := rows.Scan(&id, &title, &published, &source, &url, &summary); err != nil {
			writeServerError(w, r, err)
			return
		}
		items = append(items, map[string]any{"id": id, "title": title, "publishedAt": published, "source": source, "originalUrl": url, "summary": summary})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "timezone": "UTC"})
}

func (a *API) listTemplates(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	rows, err := a.DB.Query(r.Context(), `SELECT id,category,name,coalesce(description,''),visibility,created_at,updated_at FROM templates WHERE (visibility='shared' OR owner_id=$1) AND ($2='' OR name ILIKE '%'||$2||'%' OR description ILIKE '%'||$2||'%') ORDER BY updated_at DESC LIMIT 200`, user.ID, query)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id uuid.UUID
		var category, name, description, visibility string
		var created, updated time.Time
		if err := rows.Scan(&id, &category, &name, &description, &visibility, &created, &updated); err != nil {
			writeServerError(w, r, err)
			return
		}
		items = append(items, map[string]any{"id": id, "category": category, "name": name, "description": description, "visibility": visibility, "createdAt": created, "updatedAt": updated})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *API) getTemplate(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "templateID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid template id")
		return
	}
	user, _ := currentUser(r.Context())
	var name, category, description, visibility string
	err = a.DB.QueryRow(r.Context(), `SELECT name,category,coalesce(description,''),visibility FROM templates WHERE id=$1 AND (visibility='shared' OR owner_id=$2)`, id, user.ID).Scan(&name, &category, &description, &visibility)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "template not found")
		return
	}
	var versionID uuid.UUID
	var version int
	var content string
	err = a.DB.QueryRow(r.Context(), `SELECT id,version_number,content FROM template_versions WHERE template_id=$1 ORDER BY version_number DESC LIMIT 1`, id).Scan(&versionID, &version, &content)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "TEMPLATE_VERSION_NOT_FOUND", "template has no version")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "name": name, "category": category, "description": description, "visibility": visibility, "versionId": versionID, "version": version, "content": content})
}
