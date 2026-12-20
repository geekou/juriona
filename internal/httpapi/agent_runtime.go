package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"juriona/internal/security"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/memory"
	meminmemory "trpc.group/trpc-go/trpc-agent-go/memory/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	sessioninmemory "trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/skill"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/mcp"
)

const (
	runtimeAppName       = "juriona"
	runtimeUserStateKey  = "juriona.user_id"
	runtimeRunIDStateKey = "juriona.run_id"
)

// agentRuntime owns the tRPC-Agent-Go Runner instances. A runner is isolated
// by account, while the session and memory services persist through Juriona's
// PostgreSQL-backed adapters below.
type agentRuntime struct {
	db          *pgxpool.Pool
	config      func(ctx context.Context, userID uuid.UUID) (string, string, string, bool, error)
	secrets     security.SecretManager
	mu          sync.Mutex
	runners     map[string]runner.Runner
	storageRoot string
	toolSets    map[string][]tool.ToolSet
}

func newAgentRuntime(a *API) *agentRuntime {
	return &agentRuntime{
		db:          a.DB,
		runners:     make(map[string]runner.Runner),
		secrets:     a.secretManager(),
		storageRoot: filepath.Join(a.Config.FileStorageDir, "agent-runtime"),
		toolSets:    make(map[string][]tool.ToolSet),
		config: func(ctx context.Context, userID uuid.UUID) (string, string, string, bool, error) {
			var baseURL, modelName string
			var enabled bool
			var encrypted []byte
			var keyVersion string
			if err := a.DB.QueryRow(ctx, `SELECT base_url,model,api_key_ciphertext,coalesce(api_key_key_version,'') ,enabled FROM ai_profiles WHERE user_id=$1 AND provider='deepseek'`, userID).Scan(&baseURL, &modelName, &encrypted, &keyVersion, &enabled); err != nil {
				return "", "", "", false, err
			}
			if len(encrypted) == 0 {
				return baseURL, modelName, "", enabled, nil
			}
			key, err := a.openSecret(ctx, encrypted, keyVersion)
			return baseURL, modelName, key, enabled, err
		},
	}
}

func (r *agentRuntime) invalidate(userID uuid.UUID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if current := r.runners[userID.String()]; current != nil {
		for _, toolSet := range r.toolSets[userID.String()] {
			_ = toolSet.Close()
		}
		delete(r.toolSets, userID.String())
		_ = current.Close()
		delete(r.runners, userID.String())
	}
}

func (r *agentRuntime) close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	var first error
	for key, value := range r.runners {
		for _, toolSet := range r.toolSets[key] {
			_ = toolSet.Close()
		}
		if err := value.Close(); err != nil && first == nil {
			first = err
		}
		delete(r.runners, key)
		delete(r.toolSets, key)
	}
	return first
}

func (r *agentRuntime) cancel(userID uuid.UUID, runID uuid.UUID) bool {
	r.mu.Lock()
	current := r.runners[userID.String()]
	r.mu.Unlock()
	managed, ok := current.(runner.ManagedRunner)
	if !ok {
		return false
	}
	return managed.Cancel(runID.String())
}

func (r *agentRuntime) run(ctx context.Context, userID uuid.UUID, sessionID, runID string, input, thinking, externalScope string, documentFiles []runtimeFile) (<-chan *event.Event, error) {
	baseURL, modelName, apiKey, enabled, err := r.config(ctx, userID)
	if err != nil && err != pgx.ErrNoRows {
		return nil, err
	}
	if baseURL == "" {
		baseURL = "https://api.deepseek.com"
	}
	if modelName == "" {
		modelName = "deepseek-flash"
	}
	if !enabled || apiKey == "" {
		return nil, fmt.Errorf("DeepSeek API key is not configured")
	}

	r.mu.Lock()
	current := r.runners[userID.String()]
	if current == nil {
		current, err = r.newRunner(baseURL, modelName, apiKey, userID)
		if err == nil {
			r.runners[userID.String()] = current
		}
	}
	r.mu.Unlock()
	if err != nil {
		return nil, err
	}

	message := model.NewUserMessage(input)
	for _, file := range documentFiles {
		message.AddFileIDWithName(file.ProviderID, file.Filename)
	}
	options := []agent.RunOption{
		agent.WithRequestID(runID),
		agent.WithRuntimeState(map[string]any{
			runtimeUserStateKey:  userID.String(),
			runtimeRunIDStateKey: runID,
		}),
	}
	if thinking == "none" {
		options = append(options, agent.WithModelRequestExtraFields(map[string]any{
			"thinking": map[string]string{"type": "disabled"},
		}))
	} else {
		reasoning := thinking
		if reasoning == "low" {
			reasoning = "high"
		}
		options = append(options, agent.WithModelRequestExtraFields(map[string]any{
			"thinking":         map[string]string{"type": "enabled"},
			"reasoning_effort": reasoning,
		}))
	}
	if externalScope == "public_search" {
		options = append(options, agent.WithModelRequestExtraFields(map[string]any{
			"tools": []map[string]any{
				{"type": "deepseek_web_search", "name": "deepseek_web_search"},
				{"type": "deepseek_read_url", "name": "deepseek_read_url"},
			},
		}))
	}
	return current.Run(ctx, userID.String(), sessionID, message, options...)
}

func (r *agentRuntime) newRunner(baseURL, modelName, apiKey string, userID uuid.UUID) (runner.Runner, error) {
	baseURL = strings.TrimRight(baseURL, "/")
	modelClient := openai.New(modelName,
		openai.WithAPIKey(apiKey),
		openai.WithBaseURL(baseURL),
		openai.WithVariant(openai.VariantDeepSeek),
	)
	memoryService := newRuntimeMemoryService(r.db)
	runtimeTools, toolSets, skillRepository := r.loadRuntimeTools(context.Background(), userID)
	tools := append(memoryService.Tools(), runtimeTools...)
	agentOptions := []llmagent.Option{
		llmagent.WithModel(modelClient),
		llmagent.WithInstruction("你是智律通 Juriona 的法律工作助手。只使用当前账号授权的数据；涉及案件写入、外发或破坏性操作必须请求人工确认。"),
		llmagent.WithTools(tools),
		llmagent.WithToolSets(toolSets),
		llmagent.WithRefreshToolSetsOnRun(true),
		llmagent.WithGenerationConfig(model.GenerationConfig{Stream: true}),
	}
	if skillRepository != nil {
		agentOptions = append(agentOptions, llmagent.WithSkills(skillRepository))
	}
	agentInstance := llmagent.New("juriona-assistant-"+userID.String(), agentOptions...)
	r.toolSets[userID.String()] = toolSets
	return runner.NewRunner(
		runtimeAppName,
		agentInstance,
		runner.WithSessionService(newRuntimeSessionService(r.db)),
		runner.WithMemoryService(memoryService),
	), nil
}

func (r *agentRuntime) loadRuntimeTools(ctx context.Context, userID uuid.UUID) ([]tool.Tool, []tool.ToolSet, skill.Repository) {
	var tools []tool.Tool
	var toolSets []tool.ToolSet
	var skillRepository skill.Repository
	if err := r.materializeSkills(ctx, userID); err == nil {
		// Skills are materialized under a private per-account root. The
		// runtime keeps their filesystem boundary ready for WithSkills-based
		// agents without exposing another account's files.
		if repository, repositoryErr := skill.NewFSRepository(filepath.Join(r.storageRoot, "skills", userID.String())); repositoryErr == nil && len(repository.Summaries()) > 0 {
			skillRepository = repository
		}
	}
	rows, err := r.db.Query(ctx, `SELECT name,config_ciphertext,coalesce(key_version,'') FROM mcp_configs WHERE user_id=$1 AND enabled=true ORDER BY name`, userID)
	if err != nil {
		return tools, toolSets, skillRepository
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var encrypted []byte
		var keyVersion string
		if rows.Scan(&name, &encrypted, &keyVersion) != nil {
			continue
		}
		plaintext, err := r.secrets.Open(ctx, encrypted, keyVersion)
		if err != nil {
			continue
		}
		var config mcp.ConnectionConfig
		if json.Unmarshal([]byte(plaintext), &config) != nil {
			continue
		}
		set := mcp.NewMCPToolSet(config, mcp.WithName("mcp_"+safeRuntimeName(name)))
		initCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		initErr := set.Init(initCtx)
		cancel()
		if initErr != nil {
			_ = set.Close()
			continue
		}
		toolSets = append(toolSets, set)
	}
	return tools, toolSets, skillRepository
}

func (r *agentRuntime) materializeSkills(ctx context.Context, userID uuid.UUID) error {
	root := filepath.Join(r.storageRoot, "skills", userID.String())
	if err := os.RemoveAll(root); err != nil {
		return err
	}
	if err := os.MkdirAll(root, 0o750); err != nil {
		return err
	}
	rows, err := r.db.Query(ctx, `SELECT name,content FROM skill_configs WHERE user_id=$1 AND enabled=true ORDER BY name`, userID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name, content string
		if err := rows.Scan(&name, &content); err != nil {
			return err
		}
		dir := filepath.Join(root, safeRuntimeName(name))
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o640); err != nil {
			return err
		}
	}
	return rows.Err()
}

func safeRuntimeName(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "unnamed"
	}
	var builder strings.Builder
	for _, character := range value {
		if character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' || character >= '0' && character <= '9' || character == '-' || character == '_' || character == '.' {
			builder.WriteRune(character)
		}
	}
	if builder.Len() == 0 {
		return "unnamed"
	}
	return builder.String()
}

type runtimeFile struct {
	ProviderID string
	Filename   string
}

// persistRuntimeEvent stores the framework event as an application SSE event.
func persistRuntimeEvent(ctx context.Context, db *pgxpool.Pool, runID uuid.UUID, sequence *int, evt *event.Event) {
	if evt == nil || evt.Response == nil {
		return
	}
	data, _ := json.Marshal(evt)
	tx, err := db.Begin(ctx)
	if err != nil {
		return
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, runID.String()); err != nil {
		return
	}
	var nextSequence int
	if err := tx.QueryRow(ctx, `SELECT coalesce(max(sequence), 0)+1 FROM ai_run_events WHERE run_id=$1`, runID).Scan(&nextSequence); err != nil {
		return
	}
	*sequence = nextSequence
	eventType := "agent.event"
	if evt.Response.IsPartial {
		if len(evt.Response.Choices) > 0 && evt.Response.Choices[0].Delta.ReasoningContent != "" {
			eventType = "reasoning.delta"
		} else {
			eventType = "message.delta"
		}
	} else if evt.RunOutcome != nil {
		eventType = "run.failed"
	} else if evt.IsRunnerCompletion() {
		eventType = "run.completed"
	} else if evt.IsError() {
		eventType = "run.failed"
	}
	if _, err := tx.Exec(ctx, `INSERT INTO ai_run_events(run_id,sequence,event_type,data) VALUES($1,$2,$3,$4)`, runID, *sequence, eventType, data); err != nil {
		return
	}
	_ = tx.Commit(ctx)
}

type runtimeSessionService struct {
	base session.Service
	db   *pgxpool.Pool
}

func newRuntimeSessionService(db *pgxpool.Pool) session.Service {
	return &runtimeSessionService{base: sessioninmemory.NewSessionService(), db: db}
}

func (s *runtimeSessionService) CreateSession(ctx context.Context, key session.Key, state session.StateMap, options ...session.Option) (*session.Session, error) {
	if existing, err := s.GetSession(ctx, key); err != nil {
		return nil, err
	} else if existing != nil {
		return existing, nil
	}
	created, err := s.base.CreateSession(ctx, key, state, options...)
	if err != nil {
		return nil, err
	}
	if err := s.persist(ctx, created); err != nil {
		return nil, err
	}
	return created, nil
}

func (s *runtimeSessionService) GetSession(ctx context.Context, key session.Key, options ...session.Option) (*session.Session, error) {
	if err := key.CheckSessionKey(); err != nil {
		return nil, err
	}
	var stateData, eventData []byte
	var createdAt, updatedAt time.Time
	err := s.db.QueryRow(ctx, `SELECT state,events,created_at,updated_at FROM agent_runtime_sessions WHERE app_name=$1 AND user_id=$2 AND session_id=$3`, key.AppName, key.UserID, key.SessionID).Scan(&stateData, &eventData, &createdAt, &updatedAt)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var state session.StateMap
	var events []event.Event
	if len(stateData) > 0 {
		if err := json.Unmarshal(stateData, &state); err != nil {
			return nil, err
		}
	}
	if len(eventData) > 0 {
		if err := json.Unmarshal(eventData, &events); err != nil {
			return nil, err
		}
	}
	sess := session.NewSession(key.AppName, key.UserID, key.SessionID,
		session.WithSessionState(state),
		session.WithSessionEvents(events),
		session.WithSessionCreatedAt(createdAt),
		session.WithSessionUpdatedAt(updatedAt),
	)
	return sess, nil
}

func (s *runtimeSessionService) ListSessions(ctx context.Context, key session.UserKey, options ...session.Option) ([]*session.Session, error) {
	if err := key.CheckUserKey(); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx, `SELECT session_id FROM agent_runtime_sessions WHERE app_name=$1 AND user_id=$2 ORDER BY updated_at DESC`, key.AppName, key.UserID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]*session.Session, 0)
	for rows.Next() {
		var sessionID string
		if err := rows.Scan(&sessionID); err != nil {
			return nil, err
		}
		item, err := s.GetSession(ctx, session.Key{AppName: key.AppName, UserID: key.UserID, SessionID: sessionID})
		if err != nil {
			return nil, err
		}
		if item != nil {
			items = append(items, item)
		}
	}
	return items, rows.Err()
}

func (s *runtimeSessionService) DeleteSession(ctx context.Context, key session.Key, options ...session.Option) error {
	if err := key.CheckSessionKey(); err != nil {
		return err
	}
	_, err := s.db.Exec(ctx, `DELETE FROM agent_runtime_sessions WHERE app_name=$1 AND user_id=$2 AND session_id=$3`, key.AppName, key.UserID, key.SessionID)
	return err
}

func (s *runtimeSessionService) UpdateSessionState(ctx context.Context, key session.Key, state session.StateMap) error {
	sess, err := s.GetSession(ctx, key)
	if err != nil {
		return err
	}
	if sess == nil {
		return fmt.Errorf("session not found")
	}
	for name, value := range state {
		sess.SetState(name, value)
	}
	return s.persist(ctx, sess)
}

func (s *runtimeSessionService) AppendEvent(ctx context.Context, sess *session.Session, evt *event.Event, options ...session.Option) error {
	if sess == nil || evt == nil {
		return session.ErrNilSession
	}
	sess.UpdateUserSession(evt, options...)
	return s.persist(ctx, sess)
}

func (s *runtimeSessionService) UpdateAppState(ctx context.Context, appName string, state session.StateMap) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	for key, value := range state {
		if _, err := tx.Exec(ctx, `INSERT INTO agent_runtime_app_states(app_name,state_key,state_value) VALUES($1,$2,$3) ON CONFLICT(app_name,state_key) DO UPDATE SET state_value=EXCLUDED.state_value,updated_at=now()`, appName, key, value); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *runtimeSessionService) DeleteAppState(ctx context.Context, appName, key string) error {
	_, err := s.db.Exec(ctx, `DELETE FROM agent_runtime_app_states WHERE app_name=$1 AND state_key=$2`, appName, key)
	return err
}

func (s *runtimeSessionService) ListAppStates(ctx context.Context, appName string) (session.StateMap, error) {
	rows, err := s.db.Query(ctx, `SELECT state_key,state_value FROM agent_runtime_app_states WHERE app_name=$1`, appName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	state := make(session.StateMap)
	for rows.Next() {
		var key string
		var value []byte
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		state[key] = value
	}
	return state, rows.Err()
}

func (s *runtimeSessionService) UpdateUserState(ctx context.Context, key session.UserKey, state session.StateMap) error {
	if err := key.CheckUserKey(); err != nil {
		return err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	for name, value := range state {
		if _, err := tx.Exec(ctx, `INSERT INTO agent_runtime_user_states(app_name,user_id,state_key,state_value) VALUES($1,$2,$3,$4) ON CONFLICT(app_name,user_id,state_key) DO UPDATE SET state_value=EXCLUDED.state_value,updated_at=now()`, key.AppName, key.UserID, name, value); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *runtimeSessionService) ListUserStates(ctx context.Context, key session.UserKey) (session.StateMap, error) {
	if err := key.CheckUserKey(); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx, `SELECT state_key,state_value FROM agent_runtime_user_states WHERE app_name=$1 AND user_id=$2`, key.AppName, key.UserID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	state := make(session.StateMap)
	for rows.Next() {
		var name string
		var value []byte
		if err := rows.Scan(&name, &value); err != nil {
			return nil, err
		}
		state[name] = value
	}
	return state, rows.Err()
}

func (s *runtimeSessionService) DeleteUserState(ctx context.Context, key session.UserKey, name string) error {
	if err := key.CheckUserKey(); err != nil {
		return err
	}
	_, err := s.db.Exec(ctx, `DELETE FROM agent_runtime_user_states WHERE app_name=$1 AND user_id=$2 AND state_key=$3`, key.AppName, key.UserID, name)
	return err
}

func (s *runtimeSessionService) CreateSessionSummary(ctx context.Context, sess *session.Session, filterKey string, force bool) error {
	return nil
}

func (s *runtimeSessionService) EnqueueSummaryJob(ctx context.Context, sess *session.Session, filterKey string, force bool) error {
	return nil
}

func (s *runtimeSessionService) GetSessionSummaryText(ctx context.Context, sess *session.Session, options ...session.SummaryOption) (string, bool) {
	return "", false
}

func (s *runtimeSessionService) Close() error {
	return s.base.Close()
}

func (s *runtimeSessionService) persist(ctx context.Context, sess *session.Session) error {
	stateData, err := json.Marshal(sess.SnapshotState())
	if err != nil {
		return err
	}
	eventData, err := json.Marshal(sess.GetEvents())
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `INSERT INTO agent_runtime_sessions(app_name,user_id,session_id,state,events,created_at,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7) ON CONFLICT(app_name,user_id,session_id) DO UPDATE SET state=EXCLUDED.state,events=EXCLUDED.events,updated_at=EXCLUDED.updated_at`, sess.AppName, sess.UserID, sess.ID, stateData, eventData, sess.CreatedAt, sess.UpdatedAt)
	return err
}

type runtimeMemoryService struct {
	db         *pgxpool.Pool
	toolSource *meminmemory.MemoryService
}

func newRuntimeMemoryService(db *pgxpool.Pool) memory.Service {
	return &runtimeMemoryService{db: db, toolSource: meminmemory.NewMemoryService()}
}

func (s *runtimeMemoryService) AddMemory(ctx context.Context, key memory.UserKey, content string, topics []string, options ...memory.AddOption) error {
	if err := key.CheckUserKey(); err != nil {
		return err
	}
	value := runtimeMemoryValue(content, topics, options)
	id := runtimeMemoryID(key, value)
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `INSERT INTO agent_runtime_memories(id,app_name,user_id,memory_data) VALUES($1,$2,$3,$4) ON CONFLICT(id) DO UPDATE SET memory_data=EXCLUDED.memory_data,updated_at=now(),deleted_at=NULL`, id, key.AppName, key.UserID, data)
	return err
}

func (s *runtimeMemoryService) UpdateMemory(ctx context.Context, key memory.Key, content string, topics []string, options ...memory.UpdateOption) error {
	if err := key.CheckMemoryKey(); err != nil {
		return err
	}
	var appName, userID string
	var raw []byte
	err := s.db.QueryRow(ctx, `SELECT app_name,user_id,memory_data FROM agent_runtime_memories WHERE id=$1 AND deleted_at IS NULL`, key.MemoryID).Scan(&appName, &userID, &raw)
	if err != nil {
		return err
	}
	if appName != key.AppName || userID != key.UserID {
		return fmt.Errorf("memory is not owned by user")
	}
	value := runtimeMemoryValue(content, topics, nil)
	newID := runtimeMemoryID(memory.UserKey{AppName: appName, UserID: userID}, value)
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `UPDATE agent_runtime_memories SET deleted_at=now(),updated_at=now() WHERE id=$1`, key.MemoryID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO agent_runtime_memories(id,app_name,user_id,memory_data) VALUES($1,$2,$3,$4) ON CONFLICT(id) DO UPDATE SET memory_data=EXCLUDED.memory_data,updated_at=now(),deleted_at=NULL`, newID, appName, userID, data); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *runtimeMemoryService) DeleteMemory(ctx context.Context, key memory.Key) error {
	if err := key.CheckMemoryKey(); err != nil {
		return err
	}
	_, err := s.db.Exec(ctx, `UPDATE agent_runtime_memories SET deleted_at=now(),updated_at=now() WHERE id=$1 AND app_name=$2 AND user_id=$3 AND deleted_at IS NULL`, key.MemoryID, key.AppName, key.UserID)
	return err
}

func (s *runtimeMemoryService) ClearMemories(ctx context.Context, key memory.UserKey) error {
	if err := key.CheckUserKey(); err != nil {
		return err
	}
	_, err := s.db.Exec(ctx, `UPDATE agent_runtime_memories SET deleted_at=now(),updated_at=now() WHERE app_name=$1 AND user_id=$2 AND deleted_at IS NULL`, key.AppName, key.UserID)
	return err
}

func (s *runtimeMemoryService) ReadMemories(ctx context.Context, key memory.UserKey, limit int) ([]*memory.Entry, error) {
	if err := key.CheckUserKey(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.Query(ctx, `SELECT id,memory_data,created_at,updated_at FROM agent_runtime_memories WHERE app_name=$1 AND user_id=$2 AND deleted_at IS NULL ORDER BY updated_at DESC LIMIT $3`, key.AppName, key.UserID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRuntimeMemories(rows, key), nil
}

func (s *runtimeMemoryService) SearchMemories(ctx context.Context, key memory.UserKey, query string, options ...memory.SearchOption) ([]*memory.Entry, error) {
	if err := key.CheckUserKey(); err != nil {
		return nil, err
	}
	searchOptions := memory.ResolveSearchOptions(query, options)
	limit := searchOptions.MaxResults
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.Query(ctx, `SELECT id,memory_data,created_at,updated_at FROM agent_runtime_memories WHERE app_name=$1 AND user_id=$2 AND deleted_at IS NULL AND memory_data->>'memory' ILIKE '%'||$3||'%' ORDER BY updated_at DESC LIMIT $4`, key.AppName, key.UserID, query, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRuntimeMemories(rows, key), nil
}

func (s *runtimeMemoryService) Tools() []tool.Tool { return s.toolSource.Tools() }
func (s *runtimeMemoryService) EnqueueAutoMemoryJob(context.Context, *session.Session) error {
	return nil
}
func (s *runtimeMemoryService) Close() error { return s.toolSource.Close() }

func runtimeMemoryValue(content string, topics []string, options []memory.AddOption) memory.Memory {
	now := time.Now().UTC()
	value := memory.Memory{Memory: content, Topics: topics, LastUpdated: &now}
	if metadata := memory.ResolveAddOptions(options); metadata != nil {
		value.Kind = metadata.Kind
		value.EventTime = metadata.EventTime
		value.Participants = metadata.Participants
		value.Location = metadata.Location
	}
	return value
}

func runtimeMemoryID(key memory.UserKey, value memory.Memory) string {
	identity := value
	identity.LastUpdated = nil
	data, _ := json.Marshal(identity)
	sum := sha256.Sum256(append([]byte(key.AppName+":"+key.UserID+":"), data...))
	return hex.EncodeToString(sum[:])
}

type runtimeMemoryRows interface {
	Next() bool
	Scan(...any) error
}

func scanRuntimeMemories(rows runtimeMemoryRows, key memory.UserKey) []*memory.Entry {
	items := make([]*memory.Entry, 0)
	for rows.Next() {
		var id string
		var data []byte
		var created, updated time.Time
		if rows.Scan(&id, &data, &created, &updated) != nil {
			continue
		}
		var value memory.Memory
		if json.Unmarshal(data, &value) != nil {
			continue
		}
		items = append(items, &memory.Entry{ID: id, AppName: key.AppName, UserID: key.UserID, Memory: &value, CreatedAt: created, UpdatedAt: updated})
	}
	return items
}
