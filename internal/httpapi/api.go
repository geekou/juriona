package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"juriona/internal/config"
	"juriona/internal/security"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type contextKey string

const userContextKey contextKey = "juriona.user"

type User struct {
	HasAvatar   bool      `json:"hasAvatar"`
	IsAdmin     bool      `json:"isAdmin"`
	ID          uuid.UUID `json:"id"`
	Email       string    `json:"email,omitempty"`
	Phone       string    `json:"phone,omitempty"`
	Username    string    `json:"username,omitempty"`
	DisplayName string    `json:"displayName"`
	Role        string    `json:"role"`
	Status      string    `json:"status"`
}

const userColumns = `u.id, COALESCE(u.email,''), COALESCE(u.phone,''), COALESCE(u.username,''),
 u.display_name, u.role, u.status, u.avatar IS NOT NULL, u.is_admin`

func (u *User) scanTargets() []any {
	return []any{&u.ID, &u.Email, &u.Phone, &u.Username, &u.DisplayName, &u.Role, &u.Status, &u.HasAvatar, &u.IsAdmin}
}

type API struct {
	chatTransport         http.RoundTripper // Optional transport for provider tests.
	flkTransport          http.RoundTripper // Optional transport for FLK tests.
	verificationTransport http.RoundTripper // Optional transport for signup verification tests.
	DB            *pgxpool.Pool
	Config        config.Config
	Logger        *slog.Logger
	Secrets       security.SecretManager
	runtime       *agentRuntime
	runtimeOnce   sync.Once
	workerOnce    sync.Once
	workerSlots   chan struct{}
}

func (a *API) secretManager() security.SecretManager {
	if a.Secrets != nil {
		return a.Secrets
	}
	// Keep API values constructed by small tools and tests backwards
	// compatible while the main binary always injects the configured manager.
	a.Secrets = security.NewLocalSecretManager(a.Config.EncryptionKey)
	return a.Secrets
}

func (a *API) sealSecret(ctx context.Context, plaintext string) ([]byte, string, error) {
	return a.secretManager().Seal(ctx, plaintext)
}

func (a *API) openSecret(ctx context.Context, ciphertext []byte, keyVersion string) (string, error) {
	return a.secretManager().Open(ctx, ciphertext, keyVersion)
}

func (a *API) agentRuntime() *agentRuntime {
	a.runtimeOnce.Do(func() { a.runtime = newAgentRuntime(a) })
	return a.runtime
}

func (a *API) Close() error {
	if a.runtime == nil {
		return nil
	}
	return a.runtime.close()
}

func (a *API) Routes() http.Handler {
	r := chi.NewRouter()
	r.Use(a.requestID)
	r.Use(a.recoverer)
	r.Use(a.cors)
	r.Get("/healthz", a.health)
	r.Get("/openapi.yaml", a.openapi)
	r.Get("/docs", a.apiDocs)
	r.Get("/docs/", a.apiDocs)
	r.Route("/api/v1", func(r chi.Router) {
		r.Post("/auth/login", a.login)
		r.Post("/auth/refresh", a.refresh)
		r.Post("/auth/email-verifications", a.sendEmailVerification)
		r.Post("/auth/password-resets", a.requestPasswordReset)
		r.Post("/auth/password-resets/confirm", a.confirmPasswordReset)
		r.Post("/auth/register", a.register)
		r.Group(func(r chi.Router) {
			r.Use(a.authenticate)
			r.Post("/auth/logout", a.logout)
			r.Get("/me", a.me)
			r.Patch("/me", a.updateMe)
			r.Put("/me/email", a.changeEmail)
			r.Put("/me/phone", a.changePhone)
			r.Put("/me/username", a.changeUsername)
			r.Put("/me/password", a.changePassword)
			r.Get("/me/avatar", a.getAvatar)
			r.Put("/me/avatar", a.putAvatar)
			r.Delete("/me/avatar", a.deleteAvatar)
			r.Get("/me/navigation", a.listNavigation)
			r.Post("/me/navigation", a.createNavigation(false))
			r.Put("/me/navigation/order", a.reorderNavigation(false))
			r.Patch("/me/navigation/{linkID}", a.updateNavigation(false))
			r.Delete("/me/navigation/{linkID}", a.deleteNavigation(false))
			r.Patch("/me/navigation/{linkID}/preferences", a.updateNavigationPreferences)
			r.Get("/dashboard", a.dashboard)
			r.Get("/cases", a.listCases)
			r.Post("/cases", a.createCase)
			r.Get("/cases/options", a.caseOptions)
			r.Get("/cases/statistics", a.caseStatistics)
			r.Get("/cases/{caseID}", a.getCase)
			r.Patch("/cases/{caseID}", a.updateCase)
			r.Delete("/cases/{caseID}", a.deleteCase)
			r.Post("/cases/{caseID}/close", a.closeCase)
			r.Post("/cases/{caseID}/reopen", a.reopenCase)
			r.Get("/cases/{caseID}/print", a.printCase)
			r.Get("/cases/{caseID}/matters", a.listMatters)
			r.Post("/cases/{caseID}/matters", a.createMatter)
			r.Patch("/cases/{caseID}/matters/{matterID}", a.updateMatter)
			r.Delete("/cases/{caseID}/matters/{matterID}", a.deleteMatter)
			r.Get("/cases/{caseID}/collaborators", a.listCollaborators)
			r.Post("/cases/{caseID}/collaborators", a.addCollaborator)
			r.Delete("/cases/{caseID}/collaborators/{userID}", a.removeCollaborator)
			r.Get("/cases/{caseID}/parties", a.listParties)
			r.Post("/cases/{caseID}/parties", a.createParty)
			r.Patch("/cases/{caseID}/parties/{partyID}", a.updateParty)
			r.Delete("/cases/{caseID}/parties/{partyID}", a.deleteParty)
			r.Get("/clients", a.listClients)
			r.Post("/clients", a.createClient)
			r.Get("/clients/{clientID}", a.getClient)
			r.Get("/clients/{clientID}/cases", a.listClientCases)
			r.Patch("/clients/{clientID}", a.updateClient)
			r.Delete("/clients/{clientID}", a.deleteClient)
			r.Get("/calendar-events", a.listEvents)
			r.Post("/calendar-events", a.createEvent)
			r.Patch("/calendar-events/{eventID}", a.updateEvent)
			r.Delete("/calendar-events/{eventID}", a.deleteEvent)
			r.Get("/tasks", a.listTasks)
			r.Post("/tasks", a.createTask)
			r.Patch("/tasks/{taskID}", a.updateTask)
			r.Delete("/tasks/{taskID}", a.deleteTask)
			r.Get("/cases/{caseID}/documents", a.listDocuments)
			r.Post("/cases/{caseID}/documents", a.uploadDocument)
			r.Get("/cases/{caseID}/document-folders", a.listDocumentFolders)
			r.Post("/cases/{caseID}/document-folders", a.createDocumentFolder)
			r.Get("/documents/{documentID}", a.getDocument)
			r.Patch("/documents/{documentID}", a.updateDocument)
			r.Delete("/documents/{documentID}", a.deleteDocument)
			r.Post("/documents/{documentID}/versions", a.uploadDocumentVersion)
			r.Get("/documents/{documentID}/content", a.downloadDocument)
			r.Get("/ai/chats", a.listChats)
			r.Get("/ai/models", a.listAIModels)
			r.Post("/ai/attachments", a.uploadAITemporaryAttachment)
			r.Delete("/ai/attachments/{attachmentID}", a.deleteAITemporaryAttachment)
			r.Post("/ai/chats", a.createChat)
			r.Patch("/ai/chats/{chatID}", a.renameChat)
			r.Delete("/ai/chats/{chatID}", a.deleteChat)
			r.Get("/ai/chats/{chatID}/messages", a.chatHistory)
			r.Post("/ai/chats/{chatID}/messages", a.sendChat)
			r.Post("/ai/sessions", a.createAISession)
			r.Get("/ai/sessions", a.listAISessions)
			r.Patch("/ai/sessions/{sessionID}", a.renameAISession)
			r.Delete("/ai/sessions/{sessionID}", a.deleteAISession)
			r.Get("/ai/sessions/{sessionID}/messages", a.aiSessionHistory)
			r.Post("/ai/sessions/{sessionID}/runs", a.createAIRun)
			r.Get("/ai/runs/{runID}", a.getAIRun)
			r.Get("/ai/runs/{runID}/events", a.streamAIRun)
			r.Post("/ai/runs/{runID}/cancel", a.cancelAIRun)
			r.Get("/search", a.search)
			r.Get("/me/ai-profile", a.getAIProfile)
			r.Put("/me/ai-profile", a.updateAIProfile)
			r.Get("/me/mail-profile", a.getMailProfile)
			r.Put("/me/mail-profile", a.updateMailProfile)
			r.Delete("/me/mail-profile", a.deleteMailProfile)
			r.Get("/mail/messages", a.listMailMessages)
			r.Get("/mail/messages/{sequence}", a.getMailMessage)
			r.Post("/mail/messages/send", a.sendMailMessage)
			r.Get("/mail/drafts", a.listMailDrafts)
			r.Post("/mail/drafts", a.createMailDraft)
			r.Patch("/mail/drafts/{draftID}", a.updateMailDraft)
			r.Post("/mail/drafts/{draftID}/attachments", a.attachMailDraft)
			r.Post("/mail/drafts/{draftID}/send", a.sendMailDraft)
			r.Post("/mail/drafts/{draftID}/resolve-sent", a.resolveMailDraftSent)
			r.Get("/financial-entries", a.listFinancialEntries)
			r.Post("/financial-entries", a.createFinancialEntry)
			r.Patch("/financial-entries/{entryID}", a.updateFinancialEntry)
			r.Delete("/financial-entries/{entryID}", a.deleteFinancialEntry)
			r.Get("/finance/summary", a.financeSummary)
			r.Get("/laws", a.listLegalDocuments)
			r.Get("/laws/{lawID}", a.getLegalDocument)
			r.Post("/laws/{lawID}/download", a.requestLegalOriginal)
			r.Get("/laws/{lawID}/content", a.previewLegalOriginal)
			r.Post("/cases/{caseID}/law-links", a.createCaseLawLink)
			r.Get("/cases/{caseID}/law-links", a.listCaseLawLinks)
			r.Get("/news", a.listNews)
			r.Get("/templates", a.listTemplates)
			r.Post("/templates", a.createPersonalTemplate)
			r.Get("/templates/{templateID}", a.getTemplate)
			r.Patch("/templates/{templateID}", a.updatePersonalTemplate)
			r.Delete("/templates/{templateID}", a.deletePersonalTemplate)
			r.Post("/cases/{caseID}/templates/{templateID}/save", a.saveTemplateToCase)
			r.Post("/calculators/{kind}/calculate", a.calculate)
			r.Post("/exports", a.createExport)
			r.Get("/exports", a.listExports)
			r.Get("/exports/{exportID}", a.getExport)
			r.Get("/exports/{exportID}/content", a.downloadExport)
			r.Post("/transcriptions", a.createTranscription)
			r.Get("/transcriptions", a.listTranscriptions)
			r.Get("/transcriptions/{transcriptionID}", a.getTranscription)
			r.Patch("/transcriptions/{transcriptionID}", a.updateTranscription)
			r.Post("/transcriptions/{transcriptionID}/save", a.saveTranscription)
			r.Post("/ai/write-proposals", a.createWriteProposal)
			r.Get("/ai/write-proposals", a.listWriteProposals)
			r.Post("/ai/write-proposals/{proposalID}/confirm", a.confirmWriteProposal)
			r.Get("/me/ai-memories", a.listAIMemories)
			r.Post("/me/ai-memories", a.createAIMemory)
			r.Delete("/me/ai-memories/{memoryID}", a.deleteAIMemory)
			r.Get("/me/mcp-configs", a.listMCPConfigs)
			r.Put("/me/mcp-configs/{name}", a.upsertMCPConfig)
			r.Delete("/me/mcp-configs/{name}", a.deleteMCPConfig)
			r.Get("/me/skill-configs", a.listSkillConfigs)
			r.Put("/me/skill-configs/{name}", a.upsertSkillConfig)
			r.Delete("/me/skill-configs/{name}", a.deleteSkillConfig)
			r.Get("/jobs/{jobID}", a.getJob)
			r.Post("/ai/documents/{documentID}/external-file", a.uploadDeepSeekFile)
			r.Get("/ai/external-files", a.listExternalFiles)
			r.Get("/ai/document-jobs/{jobID}", a.getDocumentAIJob)
			r.Delete("/ai/external-files/{fileID}", a.deleteExternalFile)
			r.Get("/backups", a.listBackups)
			r.Get("/restores", a.listRestores)
		})
	})
	r.Group(func(r chi.Router) {
		r.Use(a.authenticate)
		r.Use(a.requireAdmin)
		r.Post("/api/v1/admin/invitations", a.createInvitation)
		r.Post("/api/v1/admin/laws/sync", a.syncLegalCatalog)
		r.Post("/api/v1/admin/laws/sync/batch", a.queueLegalCatalogBatch)
		r.Get("/api/v1/admin/laws/sync/status", a.legalCatalogSyncStatus)
		r.Get("/api/v1/admin/templates", a.listDefaultTemplates)
		r.Post("/api/v1/admin/templates", a.createDefaultTemplate)
		r.Patch("/api/v1/admin/templates/{templateID}", a.updateDefaultTemplate)
		r.Delete("/api/v1/admin/templates/{templateID}", a.deleteDefaultTemplate)
		r.Get("/api/v1/admin/navigation", a.listDefaultNavigation)
		r.Post("/api/v1/admin/navigation", a.createNavigation(true))
		r.Put("/api/v1/admin/navigation/order", a.reorderNavigation(true))
		r.Patch("/api/v1/admin/navigation/{linkID}", a.updateNavigation(true))
		r.Delete("/api/v1/admin/navigation/{linkID}", a.deleteNavigation(true))
		r.Get("/api/v1/admin/users", a.listUsers)
		r.Patch("/api/v1/admin/users/{userID}/status", a.updateUserStatus)
		r.Get("/api/v1/admin/audit-events", a.listAuditEvents)
		r.Post("/api/v1/admin/backups", a.createBackup)
		r.Get("/api/v1/admin/backups/{backupID}", a.getBackup)
		r.Post("/api/v1/admin/restores", a.createRestore)
		r.Get("/api/v1/admin/restores/{restoreID}", a.getRestore)
		r.Post("/api/v1/admin/restores/{restoreID}/approve", a.approveRestore)
		r.Get("/api/v1/admin/security/key", a.getSecurityKeyInfo)
		r.Post("/api/v1/admin/security/key/rotate", a.rotateSecurityKey)
	})
	return r
}

func (a *API) health(w http.ResponseWriter, r *http.Request) {
	if err := a.DB.Ping(r.Context()); err != nil {
		writeError(w, r, http.StatusServiceUnavailable, "DATABASE_UNAVAILABLE", "database is unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

func (a *API) openapi(w http.ResponseWriter, r *http.Request) {
	data, err := os.ReadFile("docs/openapi.yaml")
	if err != nil {
		writeError(w, r, http.StatusNotFound, "OPENAPI_NOT_FOUND", "OpenAPI document is not available")
		return
	}
	w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
	_, _ = w.Write(data)
}

func (a *API) apiDocs(w http.ResponseWriter, r *http.Request) {
	data, err := os.ReadFile("docs/index.html")
	if err != nil {
		writeError(w, r, http.StatusNotFound, "DOCS_NOT_FOUND", "API documentation is not available")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(data)
}

func (a *API) requestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestID := r.Header.Get("X-Request-ID")
		if !validRequestID(requestID) {
			requestID = uuid.NewString()
		}
		w.Header().Set("X-Request-ID", requestID)
		next.ServeHTTP(w, r.WithContext(a.withLogger(context.WithValue(r.Context(), requestIDKey, requestID))))
	})
}

func validRequestID(value string) bool {
	if value == "" || len(value) > 128 {
		return false
	}
	for _, character := range value {
		if character < 0x20 || character == 0x7f {
			return false
		}
	}
	return true
}

const requestIDKey contextKey = "juriona.request_id"

func (a *API) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if recovered := recover(); recovered != nil {
				a.Logger.Error("panic recovered", "panic", recovered, "request_id", requestID(r.Context()))
				writeError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "internal server error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (a *API) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && (contains(a.Config.CORSOrigins, "*") || contains(a.Config.CORSOrigins, origin)) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Idempotency-Key, If-Match, X-Request-ID, Last-Event-ID, Range")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (a *API) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := r.Header.Get("Authorization")
		if !strings.HasPrefix(header, "Bearer ") {
			writeError(w, r, http.StatusUnauthorized, "UNAUTHENTICATED", "authentication is required")
			return
		}
		token := strings.TrimSpace(strings.TrimPrefix(header, "Bearer "))
		if token == "" {
			writeError(w, r, http.StatusUnauthorized, "UNAUTHENTICATED", "authentication is required")
			return
		}
		var user User
		err := a.DB.QueryRow(r.Context(), `
			SELECT `+userColumns+`
			FROM auth_sessions s JOIN users u ON u.id = s.user_id
			WHERE s.access_token_hash = $1 AND s.revoked_at IS NULL
			  AND s.access_expires_at > now() AND u.status = 'active'`, tokenHash(token)).Scan(
			user.scanTargets()...)
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, r, http.StatusUnauthorized, "UNAUTHENTICATED", "session is invalid or expired")
			return
		}
		if err != nil {
			writeServerError(w, r, err)
			return
		}
		_, _ = a.DB.Exec(r.Context(), `UPDATE auth_sessions SET last_seen_at = now() WHERE access_token_hash = $1`, tokenHash(token))
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userContextKey, user)))
	})
}

func (a *API) requireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, _ := currentUser(r.Context())
		if !user.IsAdmin {
			writeError(w, r, http.StatusForbidden, "ACTION_FORBIDDEN", "system management permission is required")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func currentUser(ctx context.Context) (User, bool) {
	user, ok := ctx.Value(userContextKey).(User)
	return user, ok
}

func requestID(ctx context.Context) string {
	value, _ := ctx.Value(requestIDKey).(string)
	return value
}

func tokenHash(value string) []byte {
	sum := sha256.Sum256([]byte(value))
	return sum[:]
}

func newToken() (string, error) {
	bytes := make([]byte, 32)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(bytes), nil
}

func (a *API) audit(ctx context.Context, actorID *uuid.UUID, action, resourceType string, resourceID *uuid.UUID, metadata map[string]any) {
	data, _ := json.Marshal(metadata)
	_, err := a.DB.Exec(ctx, `INSERT INTO audit_events(actor_id, action, resource_type, resource_id, request_id, metadata) VALUES($1,$2,$3,$4,$5,$6)`, actorID, action, resourceType, resourceID, requestID(ctx), data)
	if err != nil {
		a.Logger.Error("write audit event", "error", err)
	}
}

func (a *API) canAccessCase(ctx context.Context, userID, caseID uuid.UUID) (bool, error) {
	var allowed bool
	err := a.DB.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM cases c JOIN users u ON u.id=c.owner_id WHERE c.id = $1 AND c.owner_id = $2 AND c.deleted_at IS NULL AND u.status='active'
		UNION ALL
		SELECT 1 FROM case_collaborations cc JOIN cases c ON c.id=cc.case_id AND c.deleted_at IS NULL JOIN users u ON u.id=cc.user_id AND u.status='active' WHERE cc.case_id = $1 AND cc.user_id = $2 AND cc.revoked_at IS NULL
	)`, caseID, userID).Scan(&allowed)
	return allowed, err
}

func (a *API) isUserActive(ctx context.Context, userID uuid.UUID) (bool, error) {
	var active bool
	err := a.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE id=$1 AND status='active')`, userID).Scan(&active)
	return active, err
}

func (a *API) isCaseOwner(ctx context.Context, userID, caseID uuid.UUID) (bool, error) {
	var owner bool
	err := a.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM cases c JOIN users u ON u.id=c.owner_id WHERE c.id = $1 AND c.owner_id = $2 AND c.deleted_at IS NULL AND u.status='active')`, caseID, userID).Scan(&owner)
	return owner, err
}

func (a *API) caseAccessOrNotFound(w http.ResponseWriter, r *http.Request, caseID uuid.UUID) bool {
	user, _ := currentUser(r.Context())
	allowed, err := a.canAccessCase(r.Context(), user.ID, caseID)
	if err != nil {
		writeServerError(w, r, err)
		return false
	}
	if !allowed {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "case not found")
		return false
	}
	return true
}

func parseUUIDParam(r *http.Request, name string) (uuid.UUID, error) {
	return uuid.Parse(chi.URLParam(r, name))
}

func decodeJSON(r *http.Request, destination any) error {
	decoder := json.NewDecoder(io.LimitReader(r.Body, 2<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return fmt.Errorf("request body must contain exactly one JSON value")
		}
		return err
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"type":      "about:blank",
		"title":     http.StatusText(status),
		"status":    status,
		"code":      code,
		"message":   message,
		"requestId": requestID(r.Context()),
	})
}

func writeServerError(w http.ResponseWriter, r *http.Request, err error) {
	a := r.Context().Value(apiLoggerKey)
	if logger, ok := a.(*slog.Logger); ok {
		logger.Error("request failed", "error", err, "request_id", requestID(r.Context()))
	}
	writeError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "internal server error")
}

const apiLoggerKey contextKey = "juriona.logger"

func (a *API) withLogger(ctx context.Context) context.Context {
	return context.WithValue(ctx, apiLoggerKey, a.Logger)
}

func contains(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

func pathForStorage(root string, id uuid.UUID) string {
	return filepath.Join(root, id.String()[:2], id.String())
}

func ensureStoragePath(path string) error {
	return os.MkdirAll(filepath.Dir(path), 0o750)
}

func safeStoragePath(root, storageKey string) (string, error) {
	rootPath, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	path, err := filepath.Abs(filepath.Join(root, filepath.FromSlash(storageKey)))
	if err != nil {
		return "", err
	}
	relative, err := filepath.Rel(rootPath, path)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("storage path escapes file storage root")
	}
	return path, nil
}

func safeExistingStoragePath(root, storageKey string) (string, error) {
	path, err := safeStoragePath(root, storageKey)
	if err != nil {
		return "", err
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	resolvedRoot, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		return "", err
	}
	resolvedPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	relative, err := filepath.Rel(resolvedRoot, resolvedPath)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("storage path resolves outside file storage root")
	}
	if info, err := os.Lstat(path); err != nil {
		return "", err
	} else if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("symbolic links are not allowed for stored files")
	}
	return path, nil
}

func validateAIBaseURL(value, environment string) error {
	parsed, err := url.Parse(strings.TrimSpace(value))
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return fmt.Errorf("baseUrl must be an absolute HTTP URL")
	}
	if parsed.Scheme != "https" && !(parsed.Scheme == "http" && !strings.EqualFold(environment, "production")) {
		return fmt.Errorf("baseUrl must use HTTPS")
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return fmt.Errorf("baseUrl cannot target localhost")
	}
	if ip := net.ParseIP(host); ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() || ip.IsMulticast()) {
		return fmt.Errorf("baseUrl cannot target a private network address")
	}
	if err := rejectPrivateHost(host); err != nil {
		return fmt.Errorf("baseUrl is not reachable as a public host")
	}
	return nil
}

func externalHTTPClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			if err := rejectPrivateHost(host); err != nil {
				return nil, err
			}
			return dialer.DialContext(ctx, network, address)
		},
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, _ []*http.Request) error {
			return rejectPrivateHost(req.URL.Hostname())
		},
	}
}

func rejectPrivateHost(host string) error {
	host = strings.TrimSpace(host)
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return fmt.Errorf("external request cannot target localhost")
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() || ip.IsMulticast() {
			return fmt.Errorf("external request cannot target a private network address")
		}
		return nil
	}
	addresses, err := net.LookupIP(host)
	if err != nil {
		return err
	}
	for _, address := range addresses {
		if address.IsLoopback() || address.IsPrivate() || address.IsLinkLocalUnicast() || address.IsUnspecified() || address.IsMulticast() {
			return fmt.Errorf("external request resolves to a private network address")
		}
	}
	return nil
}

func parseTime(value string) (*time.Time, error) {
	if value == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return nil, fmt.Errorf("invalid RFC3339 time")
	}
	return &t, nil
}
