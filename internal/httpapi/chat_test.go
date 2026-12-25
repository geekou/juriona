package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

type chatRoundTrip func(*http.Request) (*http.Response, error)

func (f chatRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

const chatTestStream = ": keep-alive\r\n\r\n" + `data: {"choices":[{"delta":{"reasoning_content":"discard this"}}]}

data: {"choices":[{"delta":{"content":"你好"}}]}

data: {"choices":[{"delta":{"content":"！"},"finish_reason":"stop"}]}

data: {"choices":[],"usage":{"total_tokens":11}}

data: [DONE]

`

func TestPlainChatFrames(t *testing.T) {
	var b strings.Builder
	text, finish, err := readChatStream(strings.NewReader(chatTestStream), func(v string) error { b.WriteString(v); return nil })
	if err != nil || text != "你好！" || b.String() != text || finish != "stop" {
		t.Fatalf("bad stream: %q %q %v", text, finish, err)
	}
	for _, bad := range []string{strings.Split(chatTestStream, "data: [DONE]")[0], "data: [DONE]\n\n", "data: broken\n\n", `data: {"error":{"message":"private"}}` + "\n\n", strings.Replace(chatTestStream, "stop", "content_filter", 1)} {
		if _, _, err := readChatStream(strings.NewReader(bad), func(string) error { return nil }); err == nil {
			t.Fatal("accepted incomplete or filtered stream")
		}
	}
	if _, _, err := readChatStream(strings.NewReader(chatTestStream), func(string) error { return context.Canceled }); !errors.Is(err, context.Canceled) {
		t.Fatal("client disconnect ignored")
	}
	if _, _, err := readChatReply(strings.NewReader(`{"choices":[{"message":{"content":"blocked"},"finish_reason":"content_filter"}]}`)); !errors.Is(err, errChatRefused) {
		t.Fatal("refusal ignored")
	}
}

func TestPlainChatAccountsAndHistory(t *testing.T) {
	a := testAPI(t)
	alice := testUser(t, a, "lawyer")
	bob := testUser(t, a, "lawyer")
	ctx := context.Background()
	create := func(u User) string {
		return "/ai/chats/" + callAPI(t, a, u, "POST", "/ai/chats", `{}`, 201)["id"].(string)
	}
	path := create(alice)
	messages := path + "/messages"
	other := create(bob)
	prompt := `{"message":"第一问"}`
	callAPI(t, a, alice, "POST", messages, prompt, 409)
	callAPI(t, a, bob, "GET", messages, "", 404)
	callAPI(t, a, bob, "POST", messages, prompt, 404)
	callAPI(t, a, bob, "PATCH", path, `{"title":"other"}`, 404)
	callAPI(t, a, bob, "DELETE", path, "", 404)
	callAPI(t, a, alice, "POST", messages, `{"message":"test","apiKey":"override"}`, 400)
	callAPI(t, a, alice, "POST", messages, `{"message":"test","caseId":"x"}`, 400)
	callAPI(t, a, alice, "POST", messages, `{"message":" "}`, 400)
	callAPI(t, a, alice, "POST", "/ai/chats", `null`, 400)
	for _, u := range []User{alice, bob} {
		cipher, version, err := a.sealSecret(ctx, "mock-"+u.ID.String())
		if err != nil {
			t.Fatal(err)
		}
		_, err = a.DB.Exec(ctx, `INSERT INTO ai_profiles(user_id,provider,model,base_url,api_key_ciphertext,api_key_key_version,thinking_default,enabled) VALUES($1,'deepseek',$2,'https://192.0.2.1/v1/',$3,$4,'none',true)`, u.ID, "model-"+u.ID.String(), cipher, version)
		if err != nil {
			t.Fatal(err)
		}
	}
	want := alice
	calls := 0
	mode := "normal"
	a.chatTransport = chatRoundTrip(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.String() != "https://192.0.2.1/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer mock-"+want.ID.String() {
			t.Fatal("wrong endpoint or user key")
		}
		var payload struct {
			Model    string            `json:"model"`
			Messages []chatMessage     `json:"messages"`
			Stream   bool              `json:"stream"`
			Thinking map[string]string `json:"thinking"`
			Effort   string            `json:"reasoning_effort"`
			Safety   map[string]string `json:"safety_check"`
		}
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&payload); err != nil {
			t.Fatal(err)
		}
		if payload.Model != "model-"+want.ID.String() || payload.Safety["level"] != "high" {
			t.Fatal("wrong chat settings")
		}
		status, ct, body := 200, "application/json", `{"choices":[{"message":{"role":"assistant","content":"第一答","reasoning_content":"discard this"},"finish_reason":"stop"}]}`
		switch mode {
		case "normal":
			if !reflect.DeepEqual(payload.Messages, []chatMessage{{"user", "第一问"}}) || payload.Thinking["type"] != "disabled" {
				t.Fatal("unexpected initial context")
			}
		case "stream":
			if !payload.Stream || payload.Effort != "low" || !reflect.DeepEqual(payload.Messages, []chatMessage{{"user", "第一问"}, {"assistant", "第一答"}, {"user", "第二问"}}) {
				t.Fatal("wrong follow-up context")
			}
			ct, body = "text/event-stream", chatTestStream
		case "broken":
			ct, body = "text/event-stream", strings.Split(chatTestStream, "data: [DONE]")[0]
		case "blocked":
			status, body = 401, `{"error":"secret upstream error"}`
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {ct}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	reply := callAPI(t, a, alice, "POST", messages, prompt, 200)
	if reply["answer"] != "第一答" {
		t.Fatal("unexpected answer")
	}
	want = bob
	callAPI(t, a, bob, "POST", other+"/messages", prompt, 200)
	want = alice
	stream := func() string {
		r := httptest.NewRequest("POST", "/api/v1"+messages, strings.NewReader(`{"message":"第二问","stream":true,"thinking":"low"}`))
		auth, err := a.createSession(r, alice)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+auth.AccessToken)
		w := httptest.NewRecorder()
		a.Routes().ServeHTTP(w, r)
		if w.Code != 200 || !w.Flushed || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") {
			t.Fatalf("unexpected stream %d %s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	mode = "stream"
	out := stream()
	if !strings.Contains(out, "event: chat.completed") || strings.Count(out, "event: message.delta") != 2 || strings.Contains(out, "discard this") {
		t.Fatal(out)
	}
	mode = "broken"
	out = stream()
	if !strings.Contains(out, "event: chat.failed") || strings.Contains(out, "event: chat.completed") {
		t.Fatal(out)
	}
	mode = "blocked"
	bad := callAPI(t, a, alice, "POST", messages, prompt, 502)
	if bad["code"] != "CHAT_KEY_REJECTED" || strings.Contains(bad["message"].(string), "secret") {
		t.Fatal("provider error leaked")
	}
	h := callAPI(t, a, alice, "GET", messages+"?after=1&limit=1", "", 200)
	items := h["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["answer"] != "你好！" || h["chat"].(map[string]any)["title"] != "第一问" || h["hasMore"] != false {
		t.Fatal(h)
	}
	if _, err := a.DB.Exec(ctx, `UPDATE chat_sessions SET generation=gen_random_uuid(),lease_until=now()+interval '1 minute' WHERE user_id=$1`, alice.ID); err != nil {
		t.Fatal(err)
	}
	if callAPI(t, a, alice, "POST", messages, prompt, 409)["code"] != "CHAT_BUSY" {
		t.Fatal("lease ignored")
	}
	if _, err := a.DB.Exec(ctx, `UPDATE ai_profiles SET enabled=false WHERE user_id=$1`, bob.ID); err != nil {
		t.Fatal(err)
	}
	callAPI(t, a, bob, "POST", other+"/messages", prompt, 409)
	if calls != 5 {
		t.Fatal(calls)
	}
	callAPI(t, a, alice, "PATCH", path, `{"title":"改名"}`, 200)
	if len(callAPI(t, a, alice, "GET", "/ai/chats", "", 200)["items"].([]any)) != 1 {
		t.Fatal("chat list scope")
	}
	callAPI(t, a, alice, "DELETE", path, "", 204)
	callAPI(t, a, alice, "GET", messages, "", 404)
	var count int
	if err := a.DB.QueryRow(ctx, `SELECT (SELECT count(*) FROM chat_turns)+(SELECT count(*) FROM ai_runs)+(SELECT count(*) FROM jobs)`).Scan(&count); err != nil || count != 1 || a.runtime != nil {
		t.Fatalf("unexpected side effects %d %v", count, err)
	}
}
