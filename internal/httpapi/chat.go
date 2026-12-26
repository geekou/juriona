package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type chatSession struct {
	ID        uuid.UUID  `json:"id"`
	Title     string     `json:"title"`
	Turns     int        `json:"turns"`
	Busy      bool       `json:"busy"`
	CreatedAt time.Time  `json:"createdAt"`
	UpdatedAt time.Time  `json:"updatedAt"`
	PinnedAt  *time.Time `json:"pinnedAt"`
}

const chatColumns = `id,title,turns,coalesce(lease_until>now(),false),created_at,updated_at,pinned_at`

func (c *chatSession) scan(row pgx.Row) error {
	return row.Scan(&c.ID, &c.Title, &c.Turns, &c.Busy, &c.CreatedAt, &c.UpdatedAt, &c.PinnedAt)
}

type chatTurn struct {
	Turn         int            `json:"turn"`
	Question     string         `json:"question"`
	Answer       string         `json:"answer"`
	Model        string         `json:"model"`
	FinishReason string         `json:"finishReason"`
	CreatedAt    time.Time      `json:"createdAt"`
	Sources      []chatSource   `json:"sources"`
	Attachments  []aiAttachment `json:"attachments"`
}

func chatIDParam(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := parseUUIDParam(r, "chatID")
	if err != nil {
		writeError(w, r, 400, "INVALID_ID", "invalid chat id")
	}
	return id, err == nil
}

func chatDBError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, r, 404, "RESOURCE_NOT_FOUND", "chat not found")
		return
	}
	writeServerError(w, r, err)
}

func chatPage(w http.ResponseWriter, r *http.Request, key string) (int, int, bool) {
	q := r.URL.Query()
	read := func(k string, fallback int) int {
		if !q.Has(k) {
			return fallback
		}
		i, err := strconv.ParseInt(q.Get(k), 10, 32)
		if err != nil {
			return -1
		}
		return int(i)
	}
	cursor, limit := read(key, 0), read("limit", 20)
	if cursor < 0 || limit < 1 || limit > 50 {
		writeError(w, r, 400, "INVALID_PAGE", "invalid cursor or limit")
		return 0, 0, false
	}
	return cursor, limit, true
}

func (a *API) listChats(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	offset, limit, ok := chatPage(w, r, "offset")
	if !ok {
		return
	}
	rows, err := a.DB.Query(r.Context(), `SELECT `+chatColumns+` FROM chat_sessions WHERE user_id=$1 ORDER BY pinned_at DESC NULLS LAST,updated_at DESC,id DESC LIMIT $2 OFFSET $3`, user.ID, limit+1, offset)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]chatSession, 0, limit)
	for rows.Next() {
		var c chatSession
		if err = c.scan(rows); err != nil {
			writeServerError(w, r, err)
			return
		}
		items = append(items, c)
	}
	if err = rows.Err(); err != nil {
		writeServerError(w, r, err)
		return
	}
	more := len(items) > limit
	if more {
		items = items[:limit]
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]any{"items": items, "hasMore": more})
}

func decodeChatInput(w http.ResponseWriter, r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 512<<10)
	var raw json.RawMessage
	if err := decodeJSON(r, &raw); err != nil {
		return err
	}
	if len(raw) == 0 || raw[0] != '{' {
		return errors.New("expected a JSON object")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(v)
}

func chatTitle(w http.ResponseWriter, r *http.Request, required bool) (string, bool) {
	var in struct {
		Title string `json:"title"`
	}
	err := decodeChatInput(w, r, &in)
	title := strings.TrimSpace(in.Title)
	if err != nil || (required && title == "") || utf8.RuneCountInString(title) > 120 || strings.ContainsRune(title, 0) {
		writeError(w, r, 400, "INVALID_TITLE", "invalid chat title")
		return "", false
	}
	return title, true
}

func (a *API) createChat(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	title, ok := chatTitle(w, r, false)
	if !ok {
		return
	}
	var c chatSession
	if err := c.scan(a.DB.QueryRow(r.Context(), `INSERT INTO chat_sessions(user_id,title) VALUES($1,$2) RETURNING `+chatColumns, user.ID, title)); err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "create", "chat_session", &c.ID, nil)
	writeJSON(w, 201, c)
}

func (a *API) renameChat(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	id, ok := chatIDParam(w, r)
	if !ok {
		return
	}
	input, ok := readConversationUpdate(w, r)
	if !ok {
		return
	}
	var c chatSession
	if err := c.scan(a.DB.QueryRow(r.Context(), `UPDATE chat_sessions SET title=coalesce($3,title),
		updated_at=CASE WHEN $3::text IS NULL THEN updated_at ELSE now() END,
		pinned_at=CASE WHEN $4::boolean IS NULL THEN pinned_at WHEN $4 THEN coalesce(pinned_at,now()) ELSE NULL END
		WHERE user_id=$1 AND id=$2 RETURNING `+chatColumns, user.ID, id, input.Title, input.Pinned)); err != nil {
		chatDBError(w, r, err)
		return
	}
	writeJSON(w, 200, c)
}

func (a *API) deleteChat(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	id, ok := chatIDParam(w, r)
	if !ok {
		return
	}
	tag, err := a.DB.Exec(r.Context(), `DELETE FROM chat_sessions WHERE user_id=$1 AND id=$2`, user.ID, id)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		chatDBError(w, r, pgx.ErrNoRows)
		return
	}
	a.audit(r.Context(), &user.ID, "delete", "chat_session", &id, nil)
	w.WriteHeader(204)
}

func (a *API) chatHistory(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	id, ok := chatIDParam(w, r)
	if !ok {
		return
	}
	after, limit, ok := chatPage(w, r, "after")
	if !ok {
		return
	}
	var c chatSession
	if err := c.scan(a.DB.QueryRow(r.Context(), `SELECT `+chatColumns+` FROM chat_sessions WHERE user_id=$1 AND id=$2`, user.ID, id)); err != nil {
		chatDBError(w, r, err)
		return
	}
	rows, err := a.DB.Query(r.Context(), `SELECT t.turn,t.question,t.answer,t.model,t.finish_reason,t.created_at,t.sources,t.attachments FROM chat_turns t JOIN chat_sessions c ON c.id=t.chat_id WHERE c.user_id=$1 AND c.id=$2 AND t.turn>$3 AND t.turn<=$4 ORDER BY t.turn LIMIT $5`, user.ID, id, after, c.Turns, limit)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[chatTurn])
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if items == nil {
		items = []chatTurn{}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]any{"chat": c, "items": items, "hasMore": after+len(items) < c.Turns})
}

// Keep a bounded suffix of complete turns. Never replay reasoning, tool output,
// account memory or messages from Agent sessions.
func (a *API) chatContext(ctx context.Context, userID, id uuid.UUID, message string) ([]chatMessage, error) {
	rows, err := a.DB.Query(ctx, `SELECT question,answer FROM chat_turns t JOIN chat_sessions c ON c.id=t.chat_id WHERE c.user_id=$1 AND c.id=$2 ORDER BY turn DESC LIMIT 32`, userID, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	history := []chatMessage{{"user", message}}
	budget := (256 << 10) - len(message)
	for rows.Next() {
		var q, a string
		if err := rows.Scan(&q, &a); err != nil {
			return nil, err
		}
		budget -= len(q) + len(a)
		if budget < 0 {
			break
		}
		history = append(history, chatMessage{"assistant", a}, chatMessage{"user", q})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, j := 0, len(history)-1; i < j; i, j = i+1, j-1 {
		history[i], history[j] = history[j], history[i]
	}
	return history, nil
}

func (a *API) sendChat(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	id, ok := chatIDParam(w, r)
	if !ok {
		return
	}
	var in struct {
		Message               string      `json:"message"`
		Stream                bool        `json:"stream"`
		Thinking              string      `json:"thinking"`
		WebSearch             bool        `json:"webSearch"`
		PublicSearchConfirmed bool        `json:"publicSearchConfirmed"`
		AttachmentIDs         []uuid.UUID `json:"attachmentIds"`
	}
	if err := decodeChatInput(w, r, &in); err != nil || strings.TrimSpace(in.Message) == "" || strings.ContainsRune(in.Message, 0) || len(in.Message) > 64<<10 || !contains([]string{"", "none", "low", "high", "max"}, in.Thinking) {
		writeError(w, r, 400, "INVALID_REQUEST", "invalid message or thinking mode")
		return
	}
	if len(in.AttachmentIDs) > 10 {
		writeError(w, r, 400, "INVALID_REQUEST", "too many attachments")
		return
	}
	if in.WebSearch && !in.PublicSearchConfirmed {
		writeError(w, r, 400, "PUBLIC_SEARCH_CONFIRMATION_REQUIRED", "confirm built-in web search")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	// A fenced lease serializes turns across API replicas without keeping a database
	// transaction or connection open while the model responds.
	token := uuid.New()
	tag, err := a.DB.Exec(ctx, `UPDATE chat_sessions SET generation=$3,lease_until=now()+interval '11 minutes' WHERE id=$1 AND user_id=$2 AND (lease_until IS NULL OR lease_until<=now())`, id, user.ID, token)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		var exists bool
		if err = a.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM chat_sessions WHERE id=$1 AND user_id=$2)`, id, user.ID).Scan(&exists); err != nil {
			writeServerError(w, r, err)
			return
		}
		if !exists {
			chatDBError(w, r, pgx.ErrNoRows)
			return
		}
		writeError(w, r, 409, "CHAT_BUSY", "this chat is generating a reply")
		return
	}
	saved := false
	defer func() {
		if !saved {
			cleanup, stop := context.WithTimeout(context.Background(), 3*time.Second)
			defer stop()
			_, _ = a.DB.Exec(cleanup, `UPDATE chat_sessions SET generation=NULL,lease_until=NULL WHERE id=$1 AND user_id=$2 AND generation=$3`, id, user.ID, token)
		}
	}()
	history, err := a.chatContext(ctx, user.ID, id, in.Message)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	var base, model, thinking, version string
	var encrypted []byte
	err = a.DB.QueryRow(ctx, `SELECT p.base_url,p.model,p.thinking_default,p.api_key_ciphertext,coalesce(p.api_key_key_version,'') FROM ai_profiles p JOIN users u ON u.id=p.user_id WHERE u.id=$1 AND u.status='active' AND p.provider='deepseek' AND p.enabled`, user.ID).Scan(&base, &model, &thinking, &encrypted, &version)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && len(encrypted) == 0) {
		writeError(w, r, 409, "CHAT_PROFILE_REQUIRED", "enable DeepSeek and configure your API key")
		return
	}
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if validateAIBaseURL(base, a.Config.Environment) != nil || !strings.HasPrefix(base, "https://") || strings.TrimSpace(model) == "" {
		writeError(w, r, 409, "CHAT_PROFILE_INVALID", "check your DeepSeek model and endpoint")
		return
	}
	key, err := a.openSecret(ctx, encrypted, version)
	if err != nil || strings.TrimSpace(key) == "" {
		writeError(w, r, 503, "CHAT_KEY_UNAVAILABLE", "cannot load DeepSeek credentials")
		return
	}
	if in.Thinking != "" {
		thinking = in.Thinking
	}
	active, err := a.isUserActive(ctx, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if !active {
		writeError(w, r, 401, "UNAUTHENTICATED", "account is disabled")
		return
	}
	files, err := a.resolveAIAttachments(ctx, user.ID, base, in.AttachmentIDs)
	if errors.Is(err, errAttachmentUnavailable) {
		writeError(w, r, 422, "AI_ATTACHMENT_UNAVAILABLE", err.Error())
		return
	}
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if len(files) > 0 && model != attachmentModel {
		writeError(w, r, 422, "AI_ATTACHMENT_MODEL_REQUIRED", "attachments require deepseek-flash")
		return
	}
	if in.WebSearch && (!officialDeepSeek(base) || model != attachmentModel) {
		writeError(w, r, 422, "CHAT_SEARCH_UNAVAILABLE", "built-in web search requires official DeepSeek and deepseek-flash")
		return
	}
	resp, err := a.requestChat(ctx, base, key, model, thinking, history, in.Stream, files, in.WebSearch)
	if err != nil {
		writeError(w, r, 502, "CHAT_UPSTREAM_ERROR", "could not reach DeepSeek")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		switch resp.StatusCode {
		case 401, 403:
			writeError(w, r, 502, "CHAT_KEY_REJECTED", "check your DeepSeek API key")
		case 429:
			writeError(w, r, 429, "CHAT_RATE_LIMITED", "DeepSeek rate limit reached")
		case 402:
			writeError(w, r, 502, "CHAT_BALANCE_REQUIRED", "check your DeepSeek balance")
		default:
			writeError(w, r, 502, "CHAT_UPSTREAM_ERROR", "DeepSeek request failed")
		}
		return
	}
	emit := func(name string, data any) error {
		payload, err := json.Marshal(data)
		if err != nil {
			return err
		}
		if _, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, payload); err != nil {
			return err
		}
		return http.NewResponseController(w).Flush()
	}
	fail := func(status int, code string) {
		if in.Stream {
			_ = emit("chat.failed", map[string]string{"code": code, "requestId": requestID(r.Context())})
			return
		}
		writeError(w, r, status, code, "chat could not be completed")
	}
	t := chatTurn{Question: in.Message, Model: model, Sources: []chatSource{}, Attachments: files}
	var annotations []chatAnnotation
	var searchStarted func() error
	if in.WebSearch {
		searchStarted = func() error { return emit("search.started", struct{}{}) }
	}
	if in.Stream {
		if !strings.EqualFold(strings.TrimSpace(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0]), "text/event-stream") {
			writeError(w, r, 502, "CHAT_RESPONSE_INVALID", "expected DeepSeek event stream")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Accel-Buffering", "no")
		if emit("chat.started", map[string]any{"chatId": id, "model": model}) != nil {
			return
		}
		t.Answer, t.FinishReason, err = readChatStreamProgress(resp.Body,
			func(text string) error { return emit("message.delta", map[string]string{"text": text}) },
			func() error { return emit("thinking.started", struct{}{}) }, searchStarted, &annotations)
	} else {
		t.Answer, t.FinishReason, err = readChatReplyWithCitations(resp.Body, &annotations)
	}
	if errors.Is(err, errChatRefused) {
		fail(422, "CHAT_REFUSED")
		return
	}
	if err != nil || ctx.Err() != nil {
		fail(502, "CHAT_RESPONSE_INVALID")
		return
	}
	if in.WebSearch {
		t.Answer, t.Sources = annotateChatAnswer(t.Answer, annotations)
	}
	err = a.DB.QueryRow(ctx, `WITH completed AS (
 UPDATE chat_sessions c SET turns=turns+1,updated_at=now(),generation=NULL,lease_until=NULL,
 title=CASE WHEN title='' THEN left($4::text,40) ELSE title END
 WHERE c.id=$1 AND c.user_id=$2 AND c.generation=$3 AND c.lease_until>now()
 AND EXISTS(SELECT 1 FROM users WHERE id=$2 AND status='active') RETURNING id,turns
 ) INSERT INTO chat_turns(chat_id,turn,question,answer,model,finish_reason,sources,attachments)
 SELECT id,turns,$5,$6,$7,$8,$9,$10 FROM completed RETURNING turn,created_at`, id, user.ID, token, strings.Join(strings.Fields(in.Message), " "), in.Message, t.Answer, t.Model, t.FinishReason, mustJSON(t.Sources), mustJSON(files)).Scan(&t.Turn, &t.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			fail(409, "CHAT_CHANGED")
		} else {
			fail(500, "CHAT_SAVE_FAILED")
		}
		return
	}
	saved = true
	if in.Stream {
		if in.WebSearch && emit("search.completed", map[string]any{"sources": t.Sources, "answer": t.Answer}) != nil {
			return
		}
		_ = emit("chat.completed", map[string]any{"turn": t.Turn, "finishReason": t.FinishReason, "createdAt": t.CreatedAt})
		return
	}
	writeJSON(w, 200, t)
}
