package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type aiModelChoice struct {
	ID          string `json:"id"`
	Attachments bool   `json:"attachments"`
}

func (a *API) aiModelOptions(ctx context.Context, user uuid.UUID) (string, string, []aiModelChoice, error) {
	modelName, thinking, base := a.Config.DeepSeekModel, "high", a.Config.DeepSeekBaseURL
	var storedModel, storedThinking, storedBase string
	err := a.DB.QueryRow(ctx, `SELECT model,thinking_default,base_url FROM ai_profiles WHERE user_id=$1 AND provider='deepseek'`, user).Scan(&storedModel, &storedThinking, &storedBase)
	if err == nil {
		modelName, thinking, base = storedModel, storedThinking, storedBase
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return "", "", nil, err
	}
	if modelName == "" {
		modelName = attachmentModel
	}
	if thinking == "" {
		thinking = "high"
	}
	models := []aiModelChoice{{ID: modelName, Attachments: modelName == attachmentModel}}
	if officialDeepSeek(base) {
		for _, id := range []string{attachmentModel, "deepseek-v4-pro"} {
			if id != modelName {
				models = append(models, aiModelChoice{ID: id, Attachments: id == attachmentModel})
			}
		}
	}
	return modelName, thinking, models, nil
}

func (a *API) listAIModels(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	defaultModel, thinking, models, err := a.aiModelOptions(r.Context(), user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]any{"defaultModel": defaultModel, "thinkingDefault": thinking, "items": models})
}

func aiSessionLookupError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, r, 404, "RESOURCE_NOT_FOUND", "AI session not found")
		return
	}
	writeServerError(w, r, err)
}

type conversationUpdate struct {
	Title  *string `json:"title"`
	Pinned *bool   `json:"pinned"`
}

func readConversationUpdate(w http.ResponseWriter, r *http.Request) (conversationUpdate, bool) {
	var input conversationUpdate
	if err := decodeChatInput(w, r, &input); err != nil || (input.Title == nil && input.Pinned == nil) {
		writeError(w, r, 400, "INVALID_REQUEST", "provide a title or pinned state")
		return input, false
	}
	if input.Title != nil {
		title := strings.TrimSpace(*input.Title)
		if title == "" || utf8.RuneCountInString(title) > 120 || strings.ContainsRune(title, 0) {
			writeError(w, r, 400, "INVALID_TITLE", "invalid chat title")
			return input, false
		}
		input.Title = &title
	}
	return input, true
}

func (a *API) renameAISession(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUIDParam(r, "sessionID")
	if err != nil {
		writeError(w, r, 400, "INVALID_ID", "invalid session id")
		return
	}
	input, ok := readConversationUpdate(w, r)
	if !ok {
		return
	}
	user, _ := currentUser(r.Context())
	var title string
	var updated time.Time
	var pinned *time.Time
	err = a.DB.QueryRow(r.Context(), `UPDATE ai_sessions SET title=coalesce($3,title),
		updated_at=CASE WHEN $3::text IS NULL THEN updated_at ELSE now() END,
		pinned_at=CASE WHEN $4::boolean IS NULL THEN pinned_at WHEN $4 THEN coalesce(pinned_at,now()) ELSE NULL END
		WHERE id=$1 AND user_id=$2 RETURNING coalesce(title,''),updated_at,pinned_at`, id, user.ID, input.Title, input.Pinned).Scan(&title, &updated, &pinned)
	if err != nil {
		aiSessionLookupError(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]any{"id": id, "title": title, "updatedAt": updated, "pinnedAt": pinned})
}

func (a *API) deleteAISession(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUIDParam(r, "sessionID")
	if err != nil {
		writeError(w, r, 400, "INVALID_ID", "invalid session id")
		return
	}
	ctx := r.Context()
	user, _ := currentUser(ctx)
	tx, err := a.DB.Begin(ctx)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer tx.Rollback(ctx)
	var owned uuid.UUID
	err = tx.QueryRow(ctx, `SELECT id FROM ai_sessions WHERE id=$1 AND user_id=$2 FOR UPDATE`, id, user.ID).Scan(&owned)
	if err != nil {
		aiSessionLookupError(w, r, err)
		return
	}
	var busy bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM ai_runs WHERE session_id=$1 AND status IN ('queued','running'))`, id).Scan(&busy); err != nil {
		writeServerError(w, r, err)
		return
	}
	if busy {
		writeError(w, r, 409, "AI_SESSION_BUSY", "cancel or finish the active run before deleting the session")
		return
	}
	if _, err := tx.Exec(ctx, `DELETE FROM agent_runtime_sessions WHERE app_name=$1 AND user_id=$2 AND session_id=$3`, runtimeAppName, user.ID, id.String()); err != nil {
		writeServerError(w, r, err)
		return
	}
	if _, err := tx.Exec(ctx, `DELETE FROM jobs WHERE owner_id=$1 AND kind='ai_run' AND payload->>'runId' IN (SELECT id::text FROM ai_runs WHERE session_id=$2)`, user.ID, id); err != nil {
		writeServerError(w, r, err)
		return
	}
	if _, err := tx.Exec(ctx, `DELETE FROM ai_sessions WHERE id=$1`, id); err != nil {
		writeServerError(w, r, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(ctx, &user.ID, "delete", "ai_session", &id, nil)
	w.WriteHeader(204)
}

func (a *API) aiSessionHistory(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUIDParam(r, "sessionID")
	if err != nil {
		writeError(w, r, 400, "INVALID_ID", "invalid session id")
		return
	}
	offset, limit, ok := chatPage(w, r, "offset")
	if !ok {
		return
	}
	ctx := r.Context()
	user, _ := currentUser(ctx)
	var caseID *uuid.UUID
	err = a.DB.QueryRow(ctx, `SELECT case_id FROM ai_sessions WHERE id=$1 AND user_id=$2`, id, user.ID).Scan(&caseID)
	if err != nil {
		aiSessionLookupError(w, r, err)
		return
	}
	if caseID != nil && !a.caseAccessForOwnerOrCollaborator(r, user.ID, *caseID) {
		aiSessionLookupError(w, r, pgx.ErrNoRows)
		return
	}
	type turn struct {
		RunID     uuid.UUID `json:"runId"`
		Question  string    `json:"question"`
		Answer    string    `json:"answer"`
		Model     string    `json:"model"`
		CreatedAt time.Time `json:"createdAt"`
	}
	rows, err := a.DB.Query(ctx, `SELECT r.id,coalesce(u.content,''),coalesce(m.content,''),r.model,r.created_at FROM ai_runs r
		JOIN LATERAL (SELECT content FROM ai_messages WHERE run_id=r.id AND role='user' ORDER BY created_at,id LIMIT 1) u ON true
		JOIN LATERAL (SELECT content FROM ai_messages WHERE run_id=r.id AND role='assistant' ORDER BY created_at DESC,id DESC LIMIT 1) m ON true
		WHERE r.user_id=$1 AND r.session_id=$2 AND r.status='completed' ORDER BY r.created_at,r.id LIMIT $3 OFFSET $4`, user.ID, id, limit+1, offset)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[turn])
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	more := len(items) > limit
	if more {
		items = items[:limit]
	}
	if items == nil {
		items = []turn{}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]any{"items": items, "hasMore": more})
}
