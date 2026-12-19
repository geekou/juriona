package httpapi

import (
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

func (a *API) listAIMemories(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	rows, err := a.DB.Query(r.Context(), `SELECT id,scope,content,source_run_id,expires_at,created_at,updated_at FROM ai_memories WHERE user_id=$1 AND (expires_at IS NULL OR expires_at>now()) ORDER BY updated_at DESC LIMIT 200`, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id uuid.UUID
		var scope, content string
		var runID *uuid.UUID
		var expires, created, updated *time.Time
		if err := rows.Scan(&id, &scope, &content, &runID, &expires, &created, &updated); err != nil {
			writeServerError(w, r, err)
			return
		}
		items = append(items, map[string]any{"id": id, "scope": scope, "content": content, "sourceRunId": runID, "expiresAt": expires, "createdAt": created, "updatedAt": updated})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *API) createAIMemory(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	var input struct {
		Content   string     `json:"content"`
		Scope     string     `json:"scope"`
		ExpiresAt *time.Time `json:"expiresAt"`
	}
	if err := decodeJSON(r, &input); err != nil || strings.TrimSpace(input.Content) == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "content is required")
		return
	}
	if input.Scope == "" {
		input.Scope = "private"
	}
	if input.Scope != "private" {
		writeError(w, r, http.StatusBadRequest, "INVALID_SCOPE", "memory scope must be private")
		return
	}
	var id uuid.UUID
	err := a.DB.QueryRow(r.Context(), `INSERT INTO ai_memories(user_id,scope,content,expires_at) VALUES($1,$2,$3,$4) RETURNING id`, user.ID, input.Scope, input.Content, input.ExpiresAt).Scan(&id)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "create", "ai_memory", &id, nil)
	writeJSON(w, http.StatusCreated, map[string]any{"id": id})
}

func (a *API) deleteAIMemory(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "memoryID"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid memory id")
		return
	}
	user, _ := currentUser(r.Context())
	res, err := a.DB.Exec(r.Context(), `DELETE FROM ai_memories WHERE id=$1 AND user_id=$2`, id, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if res.RowsAffected() == 0 {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "memory not found")
		return
	}
	a.audit(r.Context(), &user.ID, "delete", "ai_memory", &id, nil)
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) listMCPConfigs(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	rows, err := a.DB.Query(r.Context(), `SELECT id,name,enabled,created_at,updated_at FROM mcp_configs WHERE user_id=$1 ORDER BY name`, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id uuid.UUID
		var name string
		var enabled bool
		var created, updated time.Time
		if err := rows.Scan(&id, &name, &enabled, &created, &updated); err != nil {
			writeServerError(w, r, err)
			return
		}
		items = append(items, map[string]any{"id": id, "name": name, "enabled": enabled, "createdAt": created, "updatedAt": updated})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *API) upsertMCPConfig(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	name := chi.URLParam(r, "name")
	var input struct {
		Config  map[string]any `json:"config"`
		Enabled bool           `json:"enabled"`
	}
	if err := decodeJSON(r, &input); err != nil || input.Config == nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "config is required")
		return
	}
	ciphertext, keyVersion, err := a.sealSecret(r.Context(), string(mustJSON(input.Config)))
	if err != nil {
		writeError(w, r, http.StatusServiceUnavailable, "ENCRYPTION_UNAVAILABLE", "credential encryption is not configured")
		return
	}
	var id uuid.UUID
	err = a.DB.QueryRow(r.Context(), `INSERT INTO mcp_configs(user_id,name,config_ciphertext,key_version,enabled) VALUES($1,$2,$3,$4,$5) ON CONFLICT(user_id,name) DO UPDATE SET config_ciphertext=EXCLUDED.config_ciphertext,key_version=EXCLUDED.key_version,enabled=EXCLUDED.enabled,updated_at=now() RETURNING id`, user.ID, name, ciphertext, keyVersion, input.Enabled).Scan(&id)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "update", "mcp_config", &id, map[string]any{"name": name})
	if a.runtime != nil {
		a.runtime.invalidate(user.ID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "name": name, "enabled": input.Enabled})
}

func (a *API) deleteMCPConfig(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	name := chi.URLParam(r, "name")
	res, err := a.DB.Exec(r.Context(), `DELETE FROM mcp_configs WHERE user_id=$1 AND name=$2`, user.ID, name)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if res.RowsAffected() == 0 {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "MCP config not found")
		return
	}
	if a.runtime != nil {
		a.runtime.invalidate(user.ID)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) listSkillConfigs(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	rows, err := a.DB.Query(r.Context(), `SELECT id,name,version,enabled,created_at,updated_at FROM skill_configs WHERE user_id=$1 ORDER BY name`, user.ID)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id uuid.UUID
		var name string
		var version int
		var enabled bool
		var created, updated time.Time
		if err := rows.Scan(&id, &name, &version, &enabled, &created, &updated); err != nil {
			writeServerError(w, r, err)
			return
		}
		items = append(items, map[string]any{"id": id, "name": name, "version": version, "enabled": enabled, "createdAt": created, "updatedAt": updated})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *API) upsertSkillConfig(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	name := chi.URLParam(r, "name")
	var input struct {
		Content string `json:"content"`
		Enabled bool   `json:"enabled"`
	}
	if err := decodeJSON(r, &input); err != nil || strings.TrimSpace(input.Content) == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "content is required")
		return
	}
	var id uuid.UUID
	err := a.DB.QueryRow(r.Context(), `INSERT INTO skill_configs(user_id,name,content,version,enabled) VALUES($1,$2,$3,1,$4) ON CONFLICT(user_id,name) DO UPDATE SET content=EXCLUDED.content,version=skill_configs.version+1,enabled=EXCLUDED.enabled,updated_at=now() RETURNING id`, user.ID, name, input.Content, input.Enabled).Scan(&id)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	a.audit(r.Context(), &user.ID, "update", "skill_config", &id, map[string]any{"name": name})
	if a.runtime != nil {
		a.runtime.invalidate(user.ID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "name": name, "enabled": input.Enabled})
}

func (a *API) deleteSkillConfig(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	name := chi.URLParam(r, "name")
	res, err := a.DB.Exec(r.Context(), `DELETE FROM skill_configs WHERE user_id=$1 AND name=$2`, user.ID, name)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	if res.RowsAffected() == 0 {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "skill config not found")
		return
	}
	if a.runtime != nil {
		a.runtime.invalidate(user.ID)
	}
	w.WriteHeader(http.StatusNoContent)
}
