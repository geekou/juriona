package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
)

func TestTemplateVisibilityEditingAndCaseSave(t *testing.T) {
	a := testAPI(t)
	admin := testUser(t, a, "admin")
	user := testUser(t, a, "lawyer")
	other := testUser(t, a, "lawyer")

	private := callAPI(t, a, user, http.MethodPost, "/templates", `{"name":"私人模板","content":"第一版"}`, http.StatusCreated)
	privateID := private["id"].(string)
	callAPI(t, a, other, http.MethodGet, "/templates/"+privateID, "", http.StatusNotFound)
	callAPI(t, a, other, http.MethodPatch, "/templates/"+privateID, `{"name":"越权修改","content":"不能写入"}`, http.StatusNotFound)
	updated := callAPI(t, a, user, http.MethodPatch, "/templates/"+privateID, `{"name":"私人模板二","content":"第二版"}`, http.StatusOK)
	if updated["version"] != float64(2) {
		t.Fatalf("template version did not increase: %v", updated)
	}
	privateDetail := callAPI(t, a, user, http.MethodGet, "/templates/"+privateID, "", http.StatusOK)
	if privateDetail["content"] != "第二版" || privateDetail["name"] != "私人模板二" {
		t.Fatalf("unexpected updated template: %v", privateDetail)
	}
	if items := callAPI(t, a, other, http.MethodGet, "/templates", "", http.StatusOK)["items"].([]any); len(items) != 0 {
		t.Fatalf("private template leaked into another account's list: %v", items)
	}

	shared := callAPI(t, a, admin, http.MethodPost, "/admin/templates", `{"name":"全员模板","content":"管理版本一"}`, http.StatusCreated)
	sharedID := shared["id"].(string)
	for _, account := range []User{user, other} {
		detail := callAPI(t, a, account, http.MethodGet, "/templates/"+sharedID, "", http.StatusOK)
		if detail["content"] != "管理版本一" || detail["visibility"] != "shared" {
			t.Fatalf("shared template is not visible: %v", detail)
		}
	}
	if items := callAPI(t, a, user, http.MethodGet, "/templates", "", http.StatusOK)["items"].([]any); len(items) != 2 {
		t.Fatalf("shared template missing from user list: %v", items)
	}
	callAPI(t, a, user, http.MethodPatch, "/templates/"+sharedID, `{"name":"个人改全员","content":"篡改"}`, http.StatusNotFound)
	callAPI(t, a, user, http.MethodDelete, "/templates/"+sharedID, "", http.StatusNotFound)
	adminUpdated := callAPI(t, a, admin, http.MethodPatch, "/admin/templates/"+sharedID, `{"name":"全员模板二","content":"管理版本二"}`, http.StatusOK)
	if adminUpdated["version"] != float64(2) {
		t.Fatalf("admin template version did not increase: %v", adminUpdated)
	}

	caseID := callAPI(t, a, user, http.MethodPost, "/cases", `{"title":"模板生成文书"}`, http.StatusCreated)["id"].(string)
	body := `{"title":"已编辑的起诉状","content":"这是用户编辑后的案件文书正文。"}`
	saved := callAPI(t, a, user, http.MethodPost, "/cases/"+caseID+"/templates/"+sharedID+"/save", body, http.StatusCreated)
	documentID := saved["id"].(string)
	versions := callAPI(t, a, user, http.MethodGet, "/cases/"+caseID+"/documents", "", http.StatusOK)["items"].([]any)
	if len(versions) != 1 || versions[0].(map[string]any)["id"] != documentID || versions[0].(map[string]any)["title"] != "已编辑的起诉状" {
		t.Fatalf("saved document missing from case: %v", versions)
	}
	var storageKey string
	var filename string
	var scanStatus string
	var visibility string
	if err := a.DB.QueryRow(context.Background(), `SELECT d.visibility,v.storage_key,v.scan_status,v.original_filename FROM documents d JOIN document_versions v ON v.document_id=d.id WHERE d.id=$1`, documentID).Scan(&visibility, &storageKey, &scanStatus, &filename); err != nil {
		t.Fatal(err)
	}
	if scanStatus != "pending" || visibility != "private" {
		t.Fatalf("template document did not enter private scan flow: visibility=%s status=%s", visibility, scanStatus)
	}
	path, err := safeExistingStoragePath(a.Config.FileStorageDir, storageKey)
	if err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	archive, err := zip.NewReader(bytes.NewReader(content), int64(len(content)))
	if err != nil {
		t.Fatal(err)
	}
	documentXML := ""
	for _, part := range archive.File {
		if part.Name == "word/document.xml" {
			file, openErr := part.Open()
			if openErr != nil {
				t.Fatal(openErr)
			}
			data, readErr := io.ReadAll(file)
			_ = file.Close()
			if readErr != nil {
				t.Fatal(readErr)
			}
			documentXML = string(data)
		}
	}
	if !strings.Contains(documentXML, "这是用户编辑后的案件文书正文。") || !strings.Contains(documentXML, `w:rFonts`) {
		t.Fatalf("unexpected generated DOCX document.xml: %s", documentXML)
	}
	if !strings.HasSuffix(filename, ".docx") {
		t.Fatalf("saved template document is not named as DOCX: %s", filename)
	}
	if err := a.runFileScanJob(context.Background(), mustJSON(map[string]any{"versionId": saved["versionId"]})); err != nil {
		t.Fatal(err)
	}
	if err := a.DB.QueryRow(context.Background(), `SELECT scan_status FROM document_versions WHERE id=$1`, saved["versionId"]).Scan(&scanStatus); err != nil || scanStatus != "passed" {
		t.Fatalf("saved template document did not pass the normal scan flow: status=%s err=%v", scanStatus, err)
	}

	callAPI(t, a, user, http.MethodDelete, "/templates/"+privateID, "", http.StatusNoContent)
	callAPI(t, a, user, http.MethodGet, "/templates/"+privateID, "", http.StatusNotFound)
	callAPI(t, a, other, http.MethodDelete, "/admin/templates/"+sharedID, "", http.StatusForbidden)
	callAPI(t, a, admin, http.MethodDelete, "/admin/templates/"+sharedID, "", http.StatusNoContent)
	callAPI(t, a, user, http.MethodGet, "/templates/"+sharedID, "", http.StatusNotFound)
}

func TestRenderTemplateDOCXFormattingAndEscaping(t *testing.T) {
	document := &templateDocument{
		FontFamily:  "宋体",
		FontSize:    14,
		LineSpacing: 125,
		LineNumbers: true,
		Paragraphs: []templateParagraph{{
			Alignment:     "center",
			SpacingBefore: 6,
			SpacingAfter:  8,
			Runs: []templateRun{
				{Text: "标题 & 正文", FontFamily: "黑体", FontSize: 18, Bold: true},
				{Text: "\n下一行"},
			},
		}},
	}
	data, err := renderTemplateDOCX(document)
	if err != nil {
		t.Fatal(err)
	}
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	var xmlBody string
	for _, file := range archive.File {
		if file.Name != "word/document.xml" {
			continue
		}
		reader, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		contents, err := io.ReadAll(reader)
		_ = reader.Close()
		if err != nil {
			t.Fatal(err)
		}
		decoder := xml.NewDecoder(strings.NewReader(string(contents)))
		for {
			if _, err := decoder.Token(); err == io.EOF {
				break
			} else if err != nil {
				t.Fatalf("invalid DOCX XML: %v", err)
			}
		}
		xmlBody = string(contents)
	}
	for _, expected := range []string{`w:line="300"`, `w:jc w:val="center"`, `<w:b/>`, `&amp;`, `w:lnNumType`, `w:eastAsia="黑体"`} {
		if !strings.Contains(xmlBody, expected) {
			t.Errorf("generated DOCX is missing %q", expected)
		}
	}
}

func TestCollaboratorCanSaveTemplateAsSharedCaseDocument(t *testing.T) {
	a := testAPI(t)
	admin := testUser(t, a, "admin")
	owner := testUser(t, a, "lawyer")
	collaborator := testUser(t, a, "lawyer")
	templateID := callAPI(t, a, admin, http.MethodPost, "/admin/templates", `{"name":"共享模板","content":"正文"}`, http.StatusCreated)["id"].(string)
	caseID := callAPI(t, a, owner, http.MethodPost, "/cases", `{"title":"协作案件"}`, http.StatusCreated)["id"].(string)
	callAPI(t, a, owner, http.MethodPost, "/cases/"+caseID+"/collaborators", `{"email":"`+collaborator.Email+`"}`, http.StatusCreated)
	result := callAPI(t, a, collaborator, http.MethodPost, "/cases/"+caseID+"/templates/"+templateID+"/save", `{"title":"文书","content":"正文"}`, http.StatusCreated)
	var visibility string
	if err := a.DB.QueryRow(context.Background(), `SELECT visibility FROM documents WHERE id=$1`, result["id"]).Scan(&visibility); err != nil || visibility != "shared" {
		t.Fatalf("collaborator template document should be shared: visibility=%s err=%v", visibility, err)
	}
}

func TestTemplateInputValidation(t *testing.T) {
	a := testAPI(t)
	user := testUser(t, a, "lawyer")
	callAPI(t, a, user, http.MethodPost, "/templates", `{"name":"无正文"}`, http.StatusBadRequest)
	callAPI(t, a, user, http.MethodPost, "/templates", `{"name":"\n","content":"正文"}`, http.StatusBadRequest)
}

func TestRenderTemplateDOCXFormatting(t *testing.T) {
	document := &templateDocument{
		FontFamily:  "宋体",
		FontSize:    14,
		LineSpacing: 125,
		LineNumbers: true,
		Paragraphs: []templateParagraph{{
			Alignment:     "center",
			SpacingBefore: 6,
			SpacingAfter:  8,
			Runs: []templateRun{
				{Text: "标题 & 正文", FontFamily: "黑体", FontSize: 18, Bold: true},
				{Text: "下一行"},
			},
		}},
	}
	data, err := renderTemplateDOCX(document)
	if err != nil {
		t.Fatal(err)
	}
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	parts := make(map[string]string)
	for _, part := range archive.File {
		reader, err := part.Open()
		if err != nil {
			t.Fatal(err)
		}
		contents, err := io.ReadAll(reader)
		_ = reader.Close()
		if err != nil {
			t.Fatal(err)
		}
		parts[part.Name] = string(contents)
	}
	for _, part := range []string{"[Content_Types].xml", "_rels/.rels", "word/_rels/document.xml.rels", "word/document.xml", "word/styles.xml"} {
		if parts[part] == "" {
			t.Errorf("DOCX package is missing %s", part)
		}
	}
	for _, expected := range []string{`w:line="300"`, `w:jc w:val="center"`, `<w:b/>`, `&amp;`, `w:lnNumType`, `w:eastAsia="黑体"`} {
		if !strings.Contains(parts["word/document.xml"], expected) {
			t.Errorf("generated DOCX document is missing %q", expected)
		}
	}
}

