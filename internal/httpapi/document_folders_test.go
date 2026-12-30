package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http/httptest"
	"testing"
	"time"
)

func TestDocumentFolders(t *testing.T) {
	a := testAPI(t)
	owner := testUser(t, a, "lawyer")
	collaborator := testUser(t, a, "lawyer")
	outsider := testUser(t, a, "lawyer")
	root := "/cases/" + callAPI(t, a, owner, "POST", "/cases", `{"title":"材料归档"}`, 201)["id"].(string)
	other := "/cases/" + callAPI(t, a, owner, "POST", "/cases", `{"title":"另一案件"}`, 201)["id"].(string)
	callAPI(t, a, owner, "POST", root+"/collaborators", `{"email":"`+collaborator.Email+`"}`, 201)
	path := root + "/document-folders"
	folder := callAPI(t, a, collaborator, "POST", path, `{"name":" 证据 "}`, 201)
	folderID := folder["id"].(string)
	listed := callAPI(t, a, owner, "GET", path, "", 200)["items"].([]any)
	if len(listed) != 1 || listed[0].(map[string]any)["id"] != folderID || folder["name"] != "证据" {
		t.Fatalf("folder not shared or normalized: %v", listed)
	}
	callAPI(t, a, owner, "POST", path, `{"name":"证据"}`, 409)
	callAPI(t, a, owner, "POST", path, `{"name":"a/b"}`, 400)
	callAPI(t, a, outsider, "GET", path, "", 404)

	upload := func(user User, casePath, folder, visibility string, status int) map[string]any {
		t.Helper()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		for key, value := range map[string]string{"title": "合同", "visibility": visibility, "folderId": folder} {
			if err := form.WriteField(key, value); err != nil {
				t.Fatal(err)
			}
		}
		part, err := form.CreateFormFile("file", "合同.txt")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = io.WriteString(part, "合同正文"); err != nil {
			t.Fatal(err)
		}
		if err = form.Close(); err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "/api/v1"+casePath+"/documents", &body)
		r.Header.Set("Content-Type", form.FormDataContentType())
		w := mobileAIRequest(t, a, user, r, status)
		var result map[string]any
		if err = json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}

	upload(owner, other, folderID, "private", 404)
	shared := upload(collaborator, root, folderID, "shared", 201)
	private := upload(owner, root, "", "private", 201)
	sharedPath, privatePath := "/documents/"+shared["id"].(string), "/documents/"+private["id"].(string)
	result := callAPI(t, a, collaborator, "PATCH", sharedPath, `{"title":"改名后的合同"}`, 200)
	if result["title"] != "改名后的合同" || result["folderId"] != folderID || result["visibility"] != "shared" {
		t.Fatalf("rename changed document metadata: %v", result)
	}
	callAPI(t, a, collaborator, "PATCH", sharedPath, `{"title":"改名失败","downloadAllowed":true}`, 404)
	callAPI(t, a, collaborator, "PATCH", privatePath, `{"title":"改名失败"}`, 404)
	rows := callAPI(t, a, collaborator, "GET", root+"/documents", "", 200)["items"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["folderId"] != folderID {
		t.Fatalf("unexpected folder contents: %v", rows)
	}
	first, err := time.Parse(time.RFC3339Nano, shared["uploadedAt"].(string))
	if err != nil || result["uploadedAt"] != shared["uploadedAt"] || result["latestUploadedAt"] != shared["uploadedAt"] {
		t.Fatalf("rename changed upload time: %v, %v", result, err)
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("file", "新版.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.WriteString(part, "新版"); err != nil {
		t.Fatal(err)
	}
	if err = form.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest("POST", "/api/v1"+sharedPath+"/versions", &body)
	request.Header.Set("Content-Type", form.FormDataContentType())
	response := mobileAIRequest(t, a, collaborator, request, 201)
	var version map[string]any
	if err = json.Unmarshal(response.Body.Bytes(), &version); err != nil {
		t.Fatal(err)
	}
	second, err := time.Parse(time.RFC3339Nano, version["uploadedAt"].(string))
	if err != nil || !second.After(first) {
		t.Fatal("version timestamp missing or unchanged", err)
	}
	detail := callAPI(t, a, owner, "GET", sharedPath, "", 200)
	listedDoc := callAPI(t, a, collaborator, "GET", root+"/documents", "", 200)["items"].([]any)[0].(map[string]any)
	for _, doc := range []map[string]any{detail, listedDoc} {
		if doc["uploadedAt"] != shared["uploadedAt"] || doc["latestUploadedAt"] != version["uploadedAt"] {
			t.Fatalf("inconsistent document times %v", doc)
		}
	}
	if listedDoc["latestVersion"].(map[string]any)["uploadedAt"] != version["uploadedAt"] {
		t.Fatal("inconsistent latest version time")
	}
	for _, doc := range []map[string]any{shared, private} {
		if _, err := a.DB.Exec(context.Background(), `UPDATE document_versions SET scan_status='passed' WHERE id=$1`, doc["versionId"]); err != nil {
			t.Fatal(err)
		}
	}
	callAPI(t, a, collaborator, "POST", "/ai"+sharedPath+"/ocr", `{"confirmed":true}`, 404)
	callAPI(t, a, owner, "POST", "/ai"+privatePath+"/ocr", `{"confirmed":true}`, 404)
}
