package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

type flkTestTransport func(*http.Request) (*http.Response, error)

func (f flkTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestFLKCatalogAndOriginal(t *testing.T) {
	a := testAPI(t)
	a.Config.FLKEnabled = true
	admin := testUser(t, a, "admin")
	lawyer := testUser(t, a, "lawyer")
	const older = "0123456789abcdef0123456789abcdef"
	const newer = "1123456789abcdef0123456789abcdef"
	makeArchive := func(parts map[string]string) string {
		t.Helper()
		var buf bytes.Buffer
		writer := zip.NewWriter(&buf)
		for name, data := range parts {
			part, err := writer.Create(name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(part, data); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	docx := makeArchive(map[string]string{"[Content_Types].xml": "<Types/>", "word/document.xml": `<w:document xmlns:w="` + wordNamespace + `"><w:body>
		<w:p><w:r><w:t>施行说明，用于正文检索。</w:t></w:r></w:p>
		<w:p><w:r><w:t>第一条　诉讼</w:t></w:r><w:r><w:t>时效从规定之日起计算。</w:t></w:r></w:p>
		<w:p><w:r><w:t>第二条</w:t></w:r></w:p><w:p><w:r><w:t>申请应当提交材料。</w:t></w:r></w:p>
		<w:p><w:r><w:t>第二条之一　另行规定。</w:t></w:r></w:p></w:body></w:document>`})
	downloads := 0
	validDOCX := false
	a.flkTransport = flkTestTransport(func(r *http.Request) (*http.Response, error) {
		var body string
		switch r.URL.Host + r.URL.Path {
		case "flk.npc.gov.cn/law-search/search/list":
			var input struct {
				Query string `json:"searchContent"`
				Page  int    `json:"pageNum"`
			}
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil || r.Method != http.MethodPost || input.Query != "测试" || input.Page != 1 {
				t.Fatalf("unexpected search request: %+v %v", input, err)
			}
			body = fmt.Sprintf(`{"code":200,"total":2,"rows":[
				{"bbbs":%q,"title":"测试法","flxz":"法律","gbrq":"2020-01-01","sxx":"2"},
				{"bbbs":%q,"title":"<em>测试</em>法","titleHightLightList":[{"value":"测试"},{"value":"法"}],"flxz":"法律","gbrq":"2026-01-01","sxrq":"2026-03-01","sxx":3}]}`, older, newer)
		case "flk.npc.gov.cn/law-search/search/flfgDetails":
			switch r.URL.Query().Get("bbbs") {
			case newer:
				body = fmt.Sprintf(`{"code":200,"data":{"bbbs":%q,"title":"测试法","flxz":"法律","sxx":3,"ossFile":{"ossPdfPath":"prod/test.pdf","ossWordPath":"prod/test.docx"}}}`, newer)
			case older:
				body = fmt.Sprintf(`{"code":200,"data":{"bbbs":%q,"title":"测试法","flxz":"法律","sxx":2,"ossFile":{"ossPdfPath":"prod/old.pdf","ossWordPath":"prod/old.wps"}}}`, older)
			default:
				t.Fatalf("unexpected version: %s", r.URL)
			}
		case "flk.npc.gov.cn/law-search/download/pc":
			id, format := r.URL.Query().Get("bbbs"), r.URL.Query().Get("format")
			switch {
			case id == newer && format == "docx":
				body = `{"code":200,"data":{"url":"https://` + flkFileHost + `/prod/test.docx?signature=fixture"}}`
			case id == older && format == "wps":
				body = `{"code":200,"data":{"url":"https://` + flkFileHost + `/prod/old.wps?signature=fixture"}}`
			default:
				t.Fatalf("unexpected original request: %s", r.URL)
			}
		case flkFileHost + "/prod/test.docx":
			downloads++
			body = "<html>unavailable</html>"
			if validDOCX {
				body = docx
			}
		case flkFileHost + "/prod/old.wps":
			body = docx // An OOXML Word file with a .wps extension.
		default:
			t.Fatalf("unexpected FLK request: %s", r.URL)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body))}, nil
	})
	const syncPath = "/admin/laws/sync"
	const syncBody = `{"q":"测试","pageSize":10}`
	callAPI(t, a, lawyer, http.MethodPost, syncPath, syncBody, 403)
	for range 2 {
		result := callAPI(t, a, admin, http.MethodPost, syncPath, syncBody, 200)
		if result["synced"] != float64(2) {
			t.Fatalf("unexpected import result: %v", result)
		}
	}
	page := callAPI(t, a, lawyer, http.MethodGet, "/laws?q=测试&limit=1", "", 200)
	if page["hasMore"] != true {
		t.Fatalf("expected another local page: %v", page)
	}
	items := callAPI(t, a, lawyer, http.MethodGet, "/laws?q=测试", "", 200)["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("versions were duplicated or overwritten: %v", items)
	}
	law := items[0].(map[string]any)
	if law["title"] != "测试法" || law["sourceVersionId"] != newer || !strings.Contains(law["sourceUrl"].(string), newer) {
		t.Fatalf("unexpected catalog metadata: %v", law)
	}
	path := "/laws/" + law["id"].(string)
	if results := callAPI(t, a, lawyer, http.MethodGet, "/laws?q=诉讼时效", "", 200)["items"].([]any); len(results) != 0 {
		t.Fatalf("unindexed original was searchable: %v", results)
	}
	callAPI(t, a, lawyer, http.MethodGet, path+"/content", "", 404)
	opening := callAPI(t, a, lawyer, http.MethodGet, path, "", 200)["original"].(map[string]any)
	if opening["status"] != "queued" {
		t.Fatalf("opening a law did not start the download: %v", opening)
	}
	job := opening["jobId"].(string)
	if duplicate := callAPI(t, a, admin, http.MethodPost, path+"/download", "", 202); duplicate["jobId"] != job {
		t.Fatalf("duplicate download was queued: %v", duplicate)
	}
	ctx := context.Background()
	executeJob := func(job string, attempts int) {
		t.Helper()
		lease := uuid.New()
		var payload []byte
		if err := a.DB.QueryRow(ctx, `UPDATE jobs SET status='running',lease_token=$2,attempts=$3,locked_at=now() WHERE id=$1 RETURNING payload`, job, lease, attempts).Scan(&payload); err != nil {
			t.Fatal(err)
		}
		a.runJob(ctx, uuid.MustParse(job), lease, "legal_original", payload)
	}
	executeJob(job, 3)
	failed := callAPI(t, a, lawyer, http.MethodGet, path, "", 200)["original"].(map[string]any)
	if failed["status"] != "failed" || failed["previewUrl"] != nil {
		t.Fatalf("non-document was accepted: %v", failed)
	}
	validDOCX = true
	retry := callAPI(t, a, lawyer, http.MethodPost, path+"/download", "", 202)["jobId"].(string)
	if retry == job {
		t.Fatal("retry reused the failed job")
	}
	executeJob(retry, 1)
	detail := callAPI(t, a, lawyer, http.MethodGet, path, "", 200)
	original := detail["original"].(map[string]any)
	if original["status"] != "ready" || original["format"] != "docx" || original["indexStatus"] != "indexed" || original["previewUrl"] != "/api/v1"+path+"/content" || original["downloadedAt"] == nil || detail["effectiveOn"] == nil {
		t.Fatalf("unexpected original status: %v", detail)
	}
	articles := detail["articles"].([]any)
	if len(articles) != 3 || articles[0].(map[string]any)["articleNumber"] != "第一条" || articles[2].(map[string]any)["articleNumber"] != "第二条之一" {
		t.Fatalf("unexpected articles: %v", articles)
	}
	results := callAPI(t, a, lawyer, http.MethodGet, "/laws?q=诉讼时效&documentType=法律", "", 200)["items"].([]any)
	if len(results) != 1 {
		t.Fatalf("expected one searchable version, got %v", results)
	}
	matches := results[0].(map[string]any)["matchedArticles"].([]any)
	if len(matches) != 1 || matches[0].(map[string]any)["articleNumber"] != "第一条" || !strings.Contains(matches[0].(map[string]any)["snippet"].(string), "诉讼时效") {
		t.Fatalf("unexpected article search matches: %v", matches)
	}
	results = callAPI(t, a, lawyer, http.MethodGet, "/laws?q=施行说明", "", 200)["items"].([]any)
	if len(results) != 1 || !strings.Contains(results[0].(map[string]any)["bodySnippet"].(string), "施行说明") || len(results[0].(map[string]any)["matchedArticles"].([]any)) != 0 {
		t.Fatalf("unexpected unnumbered body match: %v", results)
	}
	callAPI(t, a, lawyer, http.MethodPost, path+"/download", "", 200)
	if downloads != 2 {
		t.Fatalf("DOCX downloaded %d times", downloads)
	}
	preview := func(path, byteRange string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1"+path+"/content", nil)
		session, err := a.createSession(req, lawyer)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+session.AccessToken)
		if byteRange != "" {
			req.Header.Set("Range", byteRange)
		}
		w := httptest.NewRecorder()
		a.Routes().ServeHTTP(w, req)
		return w
	}
	w := preview(path, "bytes=0-3")
	if w.Code != http.StatusPartialContent || w.Header().Get("Content-Type") != legalDOCXMIME || w.Body.String() != "PK\x03\x04" {
		t.Fatalf("preview did not serve a partial DOCX: %d %v %q", w.Code, w.Header(), w.Body.String())
	}
	w = preview(path, "")
	if w.Body.String() != docx {
		t.Fatal("DOCX original bytes changed")
	}
	if _, err := a.DB.Exec(ctx, `UPDATE legal_originals SET index_status='pending' WHERE document_id=$1`, law["id"]); err != nil {
		t.Fatal(err)
	}
	oldPath := "/laws/" + items[1].(map[string]any)["id"].(string)
	a.Config.FLKEnabled = false
	callAPI(t, a, lawyer, http.MethodPost, oldPath+"/download", "", 503)
	cached := callAPI(t, a, lawyer, http.MethodGet, path, "", 200)["original"].(map[string]any)
	if cached["status"] != "ready" || cached["indexStatus"] != "queued" {
		t.Fatalf("cached original not queued for indexing: %v", cached)
	}
	executeJob(cached["jobId"].(string), 1)
	if downloads != 2 {
		t.Fatalf("cached original fetched remotely again: %d", downloads)
	}
	if indexed := callAPI(t, a, lawyer, http.MethodGet, path, "", 200); indexed["articles"].([]any)[0].(map[string]any)["id"] != articles[0].(map[string]any)["id"] {
		t.Fatal("reindexing changed an existing article ID")
	}
	a.Config.FLKEnabled = true
	wordJob := callAPI(t, a, lawyer, http.MethodPost, oldPath+"/download", "", 202)["jobId"].(string)
	executeJob(wordJob, 1)
	word := callAPI(t, a, lawyer, http.MethodGet, oldPath, "", 200)["original"].(map[string]any)
	if word["status"] != "ready" || word["format"] != "wps" || word["indexStatus"] != "indexed" || word["previewUrl"] != "/api/v1"+oldPath+"/content" {
		t.Fatalf("unexpected WPS status: %v", word)
	}
	if cached := callAPI(t, a, lawyer, http.MethodPost, oldPath+"/download", "", 200); cached["format"] != "wps" {
		t.Fatalf("cached WPS did not report its format: %v", cached)
	}
	w = preview(oldPath, "")
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/x-kingsoft-wps" || w.Header().Get("Content-Disposition") != `inline; filename="law.wps"` || w.Body.String() != docx {
		t.Fatalf("preview did not return the original WPS: status=%d headers=%v", w.Code, w.Header())
	}
}

func TestFLKCatalogBatch(t *testing.T) {
	a := testAPI(t)
	a.Config.FLKEnabled = true
	admin := testUser(t, a, "admin")
	ctx := context.Background()
	requests := 0
	rejectSecondPage := true
	a.flkTransport = flkTestTransport(func(r *http.Request) (*http.Response, error) {
		requests++
		var query struct {
			Page int `json:"pageNum"`
			Size int `json:"pageSize"`
		}
		if err := json.NewDecoder(r.Body).Decode(&query); err != nil || query.Size != 1 {
			t.Fatalf("unexpected query: %+v, %v", query, err)
		}
		if query.Page == 2 && rejectSecondPage {
			return &http.Response{StatusCode: 429, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		body := fmt.Sprintf(`{"code":200,"total":2,"rows":[{"bbbs":"%032x","title":"测试目录"}]}`, query.Page)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	const path = "/admin/laws/sync/batch"
	const statusPath = "/admin/laws/sync/status"
	lawyer := testUser(t, a, "lawyer")
	callAPI(t, a, lawyer, http.MethodGet, statusPath, "", 403)
	if initial := callAPI(t, a, admin, http.MethodGet, statusPath, "", 200); initial["latestJob"] != nil || initial["localTotal"] != float64(0) {
		t.Fatalf("unexpected initial sync status: %v", initial)
	}
	job := callAPI(t, a, admin, http.MethodPost, path, `{"pageSize":1}`, 202)["jobId"].(string)
	if latest := callAPI(t, a, admin, http.MethodGet, statusPath, "", 200)["latestJob"].(map[string]any); latest["jobId"] != job || latest["status"] != "queued" || latest["lastSyncedPage"] != nil || latest["canResume"] != false {
		t.Fatalf("unexpected queued sync status: %v", latest)
	}
	duplicate := callAPI(t, a, admin, http.MethodPost, path, `{"pageSize":1}`, 409)
	if duplicate["jobId"] != job {
		t.Fatalf("conflict did not return the active job: %v", duplicate)
	}
	work := func(id string) {
		t.Helper()
		lease := uuid.New()
		var payload []byte
		if err := a.DB.QueryRow(ctx, `UPDATE jobs SET status='running',lease_token=$2,locked_at=now() WHERE id=$1 RETURNING payload`, id, lease).Scan(&payload); err != nil {
			t.Fatal(err)
		}
		a.runJob(ctx, uuid.MustParse(id), lease, "legal_catalog", payload)
	}
	assertProgress := func(id, status string, next, synced int) {
		t.Helper()
		job := callAPI(t, a, admin, http.MethodGet, "/jobs/"+id, "", 200)
		progress := job["progress"].(map[string]any)
		if job["status"] != status || progress["nextPage"] != float64(next) || progress["synced"] != float64(synced) {
			t.Fatalf("unexpected progress: %v", job)
		}
	}
	work(job)
	assertProgress(job, "queued", 2, 1)
	var availableAt time.Time
	if err := a.DB.QueryRow(ctx, `SELECT available_at FROM jobs WHERE id=$1`, job).Scan(&availableAt); err != nil || !availableAt.After(time.Now()) {
		t.Fatalf("next page was not delayed: %v %v", availableAt, err)
	}
	work(job)
	assertProgress(job, "failed", 2, 1)
	newSession := testUser(t, a, "admin")
	summary := callAPI(t, a, newSession, http.MethodGet, statusPath, "", 200)
	latest := summary["latestJob"].(map[string]any)
	progress := latest["progress"].(map[string]any)
	if summary["localTotal"] != float64(1) || latest["jobId"] != job || latest["status"] != "failed" || latest["lastSyncedPage"] != float64(1) || latest["canResume"] != true || progress["nextPage"] != float64(2) || progress["total"] != float64(2) || progress["synced"] != float64(1) {
		t.Fatalf("failed sync was not recoverable from status: %v", summary)
	}
	if requests != 2 {
		t.Fatalf("unexpected number of requests: %d", requests)
	}
	items := callAPI(t, a, admin, http.MethodGet, "/laws", "", 200)["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("successful page was not retained: %v", items)
	}
	rejectSecondPage = false
	resumed := callAPI(t, a, admin, http.MethodPost, path, `{"page":2,"pageSize":1}`, 202)["jobId"].(string)
	work(resumed)
	assertProgress(resumed, "completed", 3, 1)
	summary = callAPI(t, a, admin, http.MethodGet, statusPath, "", 200)
	latest = summary["latestJob"].(map[string]any)
	if summary["localTotal"] != float64(2) || latest["jobId"] != resumed || latest["status"] != "completed" || latest["lastSyncedPage"] != float64(2) || latest["canResume"] != false {
		t.Fatalf("resume did not update sync status: %v", summary)
	}
}
