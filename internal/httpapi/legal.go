package httpapi

import (
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

func (a *API) listLegalDocuments(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	rows, err := a.DB.Query(r.Context(), `
		SELECT id,title,document_type,coalesce(issuing_authority,''),coalesce(document_number,''),coalesce(source_url,''),published_on,effective_on,expired_on,validity_status,verification_status
		FROM legal_documents
		WHERE ($1 = '' OR title ILIKE '%' || $1 || '%' OR document_number ILIKE '%' || $1 || '%')
		ORDER BY coalesce(effective_on,published_on) DESC NULLS LAST, title LIMIT 200`, query)
	if err != nil {
		if strings.Contains(err.Error(), "case_legal_links_case_id_legal_document_id_legal_article_id_key") {
			writeError(w, r, http.StatusConflict, "LEGAL_LINK_EXISTS", "legal link already exists")
			return
		}
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id uuid.UUID
		var title, documentType, authority, number, sourceURL, validity, verification string
		var published, effective, expired *time.Time
		if err := rows.Scan(&id, &title, &documentType, &authority, &number, &sourceURL, &published, &effective, &expired, &validity, &verification); err != nil {
			writeServerError(w, r, err)
			return
		}
		items = append(items, map[string]any{"id": id, "title": title, "documentType": documentType, "issuingAuthority": authority, "documentNumber": number, "sourceUrl": sourceURL, "publishedOn": published, "effectiveOn": effective, "expiredOn": expired, "validityStatus": validity, "verificationStatus": verification})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *API) getLegalDocument(w http.ResponseWriter, r *http.Request) {
	lawID, err := uuid.Parse(chi.URLParam(r, "lawID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid law id")
		return
	}
	var title, documentType, authority, number, sourceURL, validity, verification, summary string
	var published, effective, expired *time.Time
	err = a.DB.QueryRow(r.Context(), `SELECT title,document_type,coalesce(issuing_authority,''),coalesce(document_number,''),coalesce(source_url,''),published_on,effective_on,expired_on,validity_status,verification_status,coalesce(summary,'') FROM legal_documents WHERE id=$1`, lawID).Scan(&title, &documentType, &authority, &number, &sourceURL, &published, &effective, &expired, &validity, &verification, &summary)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "legal document not found")
		return
	}
	rows, err := a.DB.Query(r.Context(), `SELECT id,article_number,coalesce(heading,''),content FROM legal_articles WHERE document_id=$1 ORDER BY article_number`, lawID)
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
	writeJSON(w, http.StatusOK, map[string]any{"id": lawID, "title": title, "documentType": documentType, "issuingAuthority": authority, "documentNumber": number, "sourceUrl": sourceURL, "publishedOn": published, "effectiveOn": effective, "expiredOn": expired, "validityStatus": validity, "verificationStatus": verification, "summary": summary, "articles": articles})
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
