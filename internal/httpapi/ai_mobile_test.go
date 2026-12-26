package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func mobileAIRequest(t *testing.T, a *API, u User, r *http.Request, status int) *httptest.ResponseRecorder {
	t.Helper()
	auth, err := a.createSession(r, u)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+auth.AccessToken)
	w := httptest.NewRecorder()
	a.Routes().ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("%s %s: got %d, want %d: %s", r.Method, r.URL.Path, w.Code, status, w.Body.String())
	}
	return w
}

func mobileAIProfile(t *testing.T, a *API, u User, model string) {
	t.Helper()
	ctx := context.Background()
	cipher, version, err := a.sealSecret(ctx, "mock-key")
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.DB.Exec(ctx, `INSERT INTO ai_profiles(user_id,provider,model,base_url,api_key_ciphertext,api_key_key_version,thinking_default,enabled)
		VALUES($1,'deepseek',$2,'https://api.deepseek.com',$3,$4,'high',true)`, u.ID, model, cipher, version)
	if err != nil {
		t.Fatal(err)
	}
}

func TestMobileAIChatSearchAndAttachments(t *testing.T) {
	a := testAPI(t)
	owner := testUser(t, a, "lawyer")
	other := testUser(t, a, "lawyer")
	mobileAIProfile(t, a, owner, attachmentModel)
	mobileAIProfile(t, a, other, attachmentModel)
	ownerChat := "/ai/chats/" + callAPI(t, a, owner, "POST", "/ai/chats", `{}`, 201)["id"].(string) + "/messages"
	otherChat := "/ai/chats/" + callAPI(t, a, other, "POST", "/ai/chats", `{}`, 201)["id"].(string) + "/messages"
	uploads, chats := 0, 0
	a.chatTransport = chatRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "api.deepseek.com" || r.Header.Get("Authorization") != "Bearer mock-key" {
			t.Fatal("unexpected provider or credential")
		}
		ct, body := "application/json", ""
		switch r.URL.Path {
		case "/files":
			uploads++
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Fatal(err)
			}
			defer r.MultipartForm.RemoveAll()
			if r.FormValue("purpose") != "text_recognition" || r.FormValue("expires_after[seconds]") != "3600" {
				t.Fatal("file purpose or retention")
			}
			body = `{"id":"file-api-private-test"}`
		case "/chat/completions":
			chats++
			input, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(input), `"file_id":"file-api-private-test"`) || !strings.Contains(string(input), `"type":"deepseek_web_search"`) || !strings.Contains(string(input), "合同规则") {
				t.Fatalf("expected the approved file and native search tool in completion payload: %s", input)
			}
			ct, body = "text/event-stream", `data: {"choices":[{"delta":{"reasoning_content":"discard this"}}]}`+"\n\n"+
				`data: {"choices":[{"delta":{},"server_tool_event":{"type":"call_started","call":{"type":"deepseek_web_search","action":{"queries":["hidden query"]}}}}]}`+"\n\n"+
				`data: {"choices":[{"delta":{"content":"你好！"}}]}`+"\n\n"+
				`data: {"choices":[{"delta":{"annotations":[{"type":"url_citation","url_citation":{"url":"https://example.org/law","title":"网页来源","start_index":0,"end_index":3}},{"type":"url_citation","url_citation":{"url":"javascript:alert(1)","start_index":0,"end_index":2}}]},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n"
		default:
			t.Fatal("unexpected provider path", r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {ct}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	upload := func(confirmed string, status int) *httptest.ResponseRecorder {
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		_ = form.WriteField("confirmed", confirmed)
		file, _ := form.CreateFormFile("file", "测试.pdf")
		_, _ = io.WriteString(file, "%PDF-1.7\nMock test fixture")
		_ = form.Close()
		r := httptest.NewRequest("POST", "/api/v1/ai/attachments", &body)
		r.Header.Set("Content-Type", form.FormDataContentType())
		return mobileAIRequest(t, a, owner, r, status)
	}
	upload("false", 400)
	w := upload("true", 201)
	var file aiAttachment
	if err := json.Unmarshal(w.Body.Bytes(), &file); err != nil || strings.Contains(w.Body.String(), "file-api-") {
		t.Fatal("provider identifier leaked or response invalid", err, w.Body.String())
	}
	callAPI(t, a, other, "POST", otherChat, fmt.Sprintf(`{"message":"without access","attachmentIds":[%q]}`, file.ID), 422)
	callAPI(t, a, owner, "POST", ownerChat, fmt.Sprintf(`{"message":"duplicate","attachmentIds":[%q,%q]}`, file.ID, file.ID), 422)
	callAPI(t, a, owner, "POST", ownerChat, `{"message":"no consent","webSearch":true}`, 400)
	input := fmt.Sprintf(`{"message":"合同规则","stream":true,"webSearch":true,"publicSearchConfirmed":true,"attachmentIds":[%q]}`, file.ID)
	stream := mobileAIRequest(t, a, owner, httptest.NewRequest("POST", "/api/v1"+ownerChat, strings.NewReader(input)), 200).Body.String()
	for _, value := range []string{"event: search.started", "event: search.completed", "event: thinking.started", "event: chat.completed", "https://example.org/law", "你好！ [1]"} {
		if !strings.Contains(stream, value) {
			t.Fatal("missing", value, stream)
		}
	}
	if strings.Contains(stream, "discard this") || strings.Contains(stream, "javascript:") || strings.Contains(stream, "hidden query") || uploads != 1 || chats != 1 {
		t.Fatal("unexpected provider calls or response", uploads, chats, stream)
	}
	history := callAPI(t, a, owner, "GET", ownerChat, "", 200)
	turn := history["items"].([]any)[0].(map[string]any)
	if len(turn["attachments"].([]any)) != 1 || len(turn["sources"].([]any)) != 1 {
		t.Fatal("history did not persist source and attachment metadata", turn)
	}
	callAPI(t, a, other, "DELETE", "/ai/attachments/"+file.ID.String(), "", 404)
	if _, err := a.DB.Exec(context.Background(), `UPDATE ai_temporary_attachments SET expires_at=now()-interval '1 second' WHERE id=$1`, file.ID); err != nil {
		t.Fatal(err)
	}
	callAPI(t, a, owner, "POST", ownerChat, input, 422)
	callAPI(t, a, owner, "DELETE", "/ai/attachments/"+file.ID.String(), "", 204)
	callAPI(t, a, owner, "POST", ownerChat, input, 422)
}

func TestPinConversations(t *testing.T) {
	a := testAPI(t)
	owner, other := testUser(t, a, "lawyer"), testUser(t, a, "lawyer")
	for _, root := range []string{"/ai/chats", "/ai/sessions"} {
		t.Run(root, func(t *testing.T) {
			first := callAPI(t, a, owner, "POST", root, `{"title":"first"}`, 201)["id"]
			second := callAPI(t, a, owner, "POST", root, `{"title":"second"}`, 201)["id"]
			path := root + "/" + first.(string)
			callAPI(t, a, other, "PATCH", path, `{"pinned":true}`, 404)
			order := func() any {
				return callAPI(t, a, owner, "GET", root, "", 200)["items"].([]any)[0].(map[string]any)["id"]
			}
			if order() != second {
				t.Fatal("wrong initial order")
			}
			pinned := callAPI(t, a, owner, "PATCH", path, `{"pinned":true}`, 200)
			if pinned["pinnedAt"] == nil || pinned["title"] != "first" || order() != first {
				t.Fatal("pin did not persist", pinned)
			}
			unpinned := callAPI(t, a, owner, "PATCH", path, `{"pinned":false}`, 200)
			if unpinned["pinnedAt"] != nil || order() != second {
				t.Fatal("unpin did not restore normal order", unpinned)
			}
		})
	}
}

func TestMobileAgentModelsAndHistory(t *testing.T) {
	a := testAPI(t)
	owner := testUser(t, a, "lawyer")
	other := testUser(t, a, "lawyer")
	mobileAIProfile(t, a, owner, "deepseek-v4-pro")
	ctx := context.Background()
	models := callAPI(t, a, owner, "GET", "/ai/models", "", 200)
	if models["defaultModel"] != "deepseek-v4-pro" || len(models["items"].([]any)) != 2 {
		t.Fatal("unexpected models", models)
	}
	id := callAPI(t, a, owner, "POST", "/ai/sessions", `{"title":"会话"}`, 201)["id"].(string)
	path := "/ai/sessions/" + id
	callAPI(t, a, other, "PATCH", path, `{"title":"别人的会话"}`, 404)
	callAPI(t, a, owner, "PATCH", path, `{"title":"新名称"}`, 200)
	callAPI(t, a, owner, "POST", path+"/runs", `{"message":"分析","model":"not-allowed"}`, 422)
	run := callAPI(t, a, owner, "POST", path+"/runs", `{"message":"分析","model":"deepseek-flash","thinking":"low"}`, 202)
	runID := run["runId"].(string)
	if run["model"] != attachmentModel || run["thinking"] != "low" {
		t.Fatal("wrong run settings", run)
	}
	callAPI(t, a, owner, "POST", path+"/runs", `{"message":"另一个请求"}`, 409)
	callAPI(t, a, owner, "DELETE", path, "", 409)
	_, err := a.DB.Exec(ctx, `UPDATE ai_runs SET status='running' WHERE id=$1`, runID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.DB.Exec(ctx, `INSERT INTO agent_runtime_sessions(app_name,user_id,session_id) VALUES($1,$2,$3)`, runtimeAppName, owner.ID, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.DB.Exec(ctx, `INSERT INTO ai_run_events(run_id,sequence,event_type,data) VALUES($1,2,'reasoning.delta','{"choices":[{"delta":{"reasoning_content":"hidden-reasoning"}}]}'),($1,3,'agent.event','{"choices":[{"message":{"role":"tool","tool_id":"tool-1","content":"hidden-output"}}]}')`, runID); err != nil {
		t.Fatal(err)
	}
	if _, err = a.DB.Exec(ctx, `INSERT INTO ai_messages(run_id,session_id,role,content,reasoning_content) VALUES($1,$2,'assistant','答案','hidden-reasoning')`, runID, id); err != nil {
		t.Fatal(err)
	}
	if _, err = a.DB.Exec(ctx, `UPDATE ai_runs SET status='completed',completed_at=now() WHERE id=$1`, runID); err != nil {
		t.Fatal(err)
	}
	stream := mobileAIRequest(t, a, owner, httptest.NewRequest("GET", "/api/v1/ai/runs/"+runID+"/events", nil), 200).Body.String()
	if !strings.Contains(stream, "tool-1") || strings.Contains(stream, "hidden-") {
		t.Fatal("unsafe Agent stream", stream)
	}
	history := callAPI(t, a, owner, "GET", path+"/messages?limit=1", "", 200)
	item := history["items"].([]any)[0].(map[string]any)
	if item["answer"] != "答案" || item["question"] != "分析" || history["hasMore"] != false {
		t.Fatal("invalid history", history)
	}
	callAPI(t, a, other, "GET", path+"/messages", "", 404)
	callAPI(t, a, owner, "DELETE", path, "", 204)
	callAPI(t, a, owner, "GET", path+"/messages", "", 404)
	var leftovers bool
	err = a.DB.QueryRow(ctx, `SELECT EXISTS(SELECT FROM agent_runtime_sessions WHERE session_id=$1) OR EXISTS(SELECT FROM jobs WHERE payload->>'runId'=$2)`, id, runID).Scan(&leftovers)
	if err != nil || leftovers {
		t.Fatal("session metadata was not removed", err)
	}
}

func TestMobileAgentWorkerUsesSelectedModelAndTemporaryFile(t *testing.T) {
	a := testAPI(t)
	owner := testUser(t, a, "lawyer")
	mobileAIProfile(t, a, owner, "deepseek-v4-pro")
	ctx := context.Background()
	session := callAPI(t, a, owner, "POST", "/ai/sessions", `{"title":"测试附件"}`, 201)["id"].(string)
	var attachment uuid.UUID
	err := a.DB.QueryRow(ctx, `INSERT INTO ai_temporary_attachments(user_id,base_url,provider_file_id,filename,byte_size,expires_at)
		VALUES($1,'https://api.deepseek.com','file-api-agent-test','试验.jpg',128,now()+interval '1 hour') RETURNING id`, owner.ID).Scan(&attachment)
	if err != nil {
		t.Fatal(err)
	}
	a.chatTransport = chatRoundTrip(func(r *http.Request) (*http.Response, error) {
		var body struct {
			Model    string          `json:"model"`
			Effort   string          `json:"reasoning_effort"`
			Messages json.RawMessage `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return nil, err
		}
		if body.Model != attachmentModel || body.Effort != "low" || !bytes.Contains(body.Messages, []byte(`"file_id":"file-api-agent-test"`)) {
			return nil, fmt.Errorf("Agent provider request lost selected model, effort or attachment: model %q effort %q messages %s", body.Model, body.Effort, body.Messages)
		}
		stream := `data: {"id":"message-1","object":"chat.completion.chunk","model":"deepseek-flash","choices":[{"index":0,"delta":{"role":"assistant","content":"已阅读附件。"},"finish_reason":null}]}` + "\n\n" +
			`data: {"id":"message-1","object":"chat.completion.chunk","model":"deepseek-flash","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(stream))}, nil
	})
	run := callAPI(t, a, owner, "POST", "/ai/sessions/"+session+"/runs", fmt.Sprintf(`{"model":"deepseek-flash","thinking":"low","message":"读取图片","attachmentIds":[%q]}`, attachment), 202)
	runID := run["runId"].(string)
	if err := a.runAIRunJob(ctx, mustJSON(map[string]string{"runId": runID})); err != nil {
		t.Fatal(err)
	}
	done := callAPI(t, a, owner, "GET", "/ai/runs/"+runID, "", 200)
	if done["status"] != "completed" {
		t.Fatal("worker did not produce an answer", done)
	}
	var history string
	if err := a.DB.QueryRow(ctx, `SELECT events::text FROM agent_runtime_sessions WHERE session_id=$1`, session).Scan(&history); err != nil || strings.Contains(history, "file-api-agent-test") {
		t.Fatal("temporary provider reference survived in runtime history", err, history)
	}
}
