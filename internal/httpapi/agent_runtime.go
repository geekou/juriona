package httpapi

import (
	"context"
	"crypto/sha256"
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
	openaiwire "github.com/openai/openai-go"
	openaiopt "github.com/openai/openai-go/option"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/chainagent"
	"trpc.group/trpc-go/trpc-agent-go/agent/claudecode"
	"trpc.group/trpc-go/trpc-agent-go/agent/codex"
	"trpc.group/trpc-go/trpc-agent-go/agent/cycleagent"
	"trpc.group/trpc-go/trpc-agent-go/agent/graphagent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	explorerpreset "trpc.group/trpc-go/trpc-agent-go/agent/llmagent/builtin"
	"trpc.group/trpc-go/trpc-agent-go/agent/parallelagent"
	"trpc.group/trpc-go/trpc-agent-go/codeexecutor/sandbox"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/graph"
	"trpc.group/trpc-go/trpc-agent-go/memory"
	memextractor "trpc.group/trpc-go/trpc-agent-go/memory/extractor"
	memtool "trpc.group/trpc-go/trpc-agent-go/memory/tool"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai"
	"trpc.group/trpc-go/trpc-agent-go/planner/builtin"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	sessioninmemory "trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/skill"
	"trpc.group/trpc-go/trpc-agent-go/team"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	agenttool "trpc.group/trpc-go/trpc-agent-go/tool/agent"
	"trpc.group/trpc-go/trpc-agent-go/tool/dynamicworkflow"
	"trpc.group/trpc-go/trpc-agent-go/tool/mcp"
)

const (
	runtimeAppName       = "juriona"
	runtimeUserStateKey  = "juriona.user_id"
	runtimeRunIDStateKey = "juriona.run_id"
)

func validAgentMode(value string) bool {
	switch agentMode(value) {
	case agentModeCoordinator, agentModeChain, agentModeParallel, agentModeCycle, agentModeTeam, agentModeSwarm, agentModeGraph, agentModeA2A, agentModeWorkflow, agentModeCodex, agentModeClaudeCode:
		return true
	default:
		return false
	}
}

// agentRuntime owns the tRPC-Agent-Go Runner instances. A runner is isolated
// by account, while the session and memory services persist through Juriona's
// PostgreSQL-backed adapters below.
type agentRuntime struct {
	db              *pgxpool.Pool
	config          func(ctx context.Context, userID uuid.UUID) (string, string, string, bool, error)
	secrets         security.SecretManager
	mu              sync.Mutex
	runners         map[string]runner.Runner
	storageRoot     string
	toolSets        map[string][]tool.ToolSet
	codeExecutors   map[string]*sandbox.CodeExecutor
	providerOptions []openaiopt.RequestOption
}

// agentMode selects the framework's official orchestration strategy. The
// default remains a coordinator LLM agent; the other modes are useful for
// explicit workflows while sharing the same Juriona session, memory, tools,
// authorization state and SSE event stream.
type agentMode string

const (
	agentModeCoordinator agentMode = "coordinator"
	agentModeChain       agentMode = "chain"
	agentModeParallel    agentMode = "parallel"
	agentModeCycle       agentMode = "cycle"
	agentModeTeam        agentMode = "team"
	agentModeSwarm       agentMode = "swarm"
	agentModeGraph       agentMode = "graph"
	agentModeA2A         agentMode = "a2a"
	agentModeWorkflow    agentMode = "workflow"
	agentModeCodex       agentMode = "codex"
	agentModeClaudeCode  agentMode = "claude_code"
)

func newAgentRuntime(a *API) *agentRuntime {
	var providerOptions []openaiopt.RequestOption
	if a.chatTransport != nil {
		providerOptions = append(providerOptions, openaiopt.WithHTTPClient(a.chatProviderClient(2*time.Minute)))
	}
	return &agentRuntime{
		db:              a.DB,
		runners:         make(map[string]runner.Runner),
		secrets:         a.secretManager(),
		storageRoot:     filepath.Join(a.Config.FileStorageDir, "agent-runtime"),
		toolSets:        make(map[string][]tool.ToolSet),
		codeExecutors:   make(map[string]*sandbox.CodeExecutor),
		providerOptions: providerOptions,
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
	prefix := userID.String() + ":"
	for key, current := range r.runners {
		if key != userID.String() && !strings.HasPrefix(key, prefix) {
			continue
		}
		for _, toolSet := range r.toolSets[key] {
			_ = toolSet.Close()
		}
		delete(r.toolSets, key)
		if executor := r.codeExecutors[key]; executor != nil {
			_ = executor.Close()
			delete(r.codeExecutors, key)
		}
		_ = current.Close()
		delete(r.runners, key)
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
		if executor := r.codeExecutors[key]; executor != nil {
			_ = executor.Close()
			delete(r.codeExecutors, key)
		}
	}
	return first
}

func (r *agentRuntime) cancel(userID uuid.UUID, runID uuid.UUID) bool {
	r.mu.Lock()
	prefix := userID.String() + ":"
	runners := make([]runner.Runner, 0)
	for key, current := range r.runners {
		if key == userID.String() || strings.HasPrefix(key, prefix) {
			runners = append(runners, current)
		}
	}
	r.mu.Unlock()
	for _, current := range runners {
		managed, ok := current.(runner.ManagedRunner)
		if ok && managed.Cancel(runID.String()) {
			return true
		}
	}
	return false
}

func (r *agentRuntime) run(ctx context.Context, userID uuid.UUID, sessionID, runID, input, thinking, externalScope, modeName, modelOverride string, documentFiles []runtimeFile) (<-chan *event.Event, error) {
	baseURL, modelName, apiKey, enabled, err := r.config(ctx, userID)
	if err != nil && err != pgx.ErrNoRows {
		return nil, err
	}
	if baseURL == "" {
		baseURL = "https://api.deepseek.com"
	}
	if modelOverride != "" {
		modelName = modelOverride
	}
	if modelName == "" {
		modelName = "deepseek-flash"
	}
	mode := agentMode(modeName)
	cliMode := mode == agentModeCodex || mode == agentModeClaudeCode
	if !cliMode && (!enabled || apiKey == "") {
		return nil, fmt.Errorf("DeepSeek API key is not configured")
	}
	if !validAgentMode(string(mode)) {
		mode = agentModeCoordinator
	}
	baseURL = strings.TrimRight(baseURL, "/")
	cacheKey := fmt.Sprintf("%s:%s:%s:%s:%x", userID, mode, modelName, baseURL, sha256.Sum256([]byte(apiKey)))
	r.mu.Lock()
	current := r.runners[cacheKey]
	if current == nil {
		current, err = r.newRunner(baseURL, modelName, apiKey, userID, mode, cacheKey)
		if err == nil {
			r.runners[cacheKey] = current
		}
	}
	r.mu.Unlock()
	if err != nil {
		return nil, err
	}

	message := model.NewUserMessage(input)
	var providerFiles []runtimeFile
	for _, file := range documentFiles {
		if file.BaseURL != "" && file.BaseURL != baseURL {
			return nil, errAttachmentUnavailable
		}
		if cliMode {
			message.AddFileIDWithName(file.ProviderID, file.Filename)
		} else {
			// Attachments go into this run's provider request, not durable runtime history.
			providerFiles = append(providerFiles, file)
		}
	}
	if len(providerFiles) > 0 {
		ctx = context.WithValue(ctx, runtimeFilesKey{}, providerFiles)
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
		options = append(options, agent.WithModelRequestExtraFields(map[string]any{
			"thinking":         map[string]string{"type": "enabled"},
			"reasoning_effort": thinking,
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

func (r *agentRuntime) newRunner(baseURL, modelName, apiKey string, userID uuid.UUID, mode agentMode, cacheKey string) (runner.Runner, error) {
	baseURL = strings.TrimRight(baseURL, "/")
	modelClient := openai.New(modelName,
		openai.WithAPIKey(apiKey),
		openai.WithBaseURL(baseURL),
		openai.WithVariant(openai.VariantDeepSeek),
		openai.WithChatRequestCallback(addRuntimeAttachments),
		openai.WithOpenAIOptions(r.providerOptions...),
	)
	memoryService := newRuntimeMemoryService(r.db, modelClient)
	runtimeTools, toolSets, skillRepository := r.loadRuntimeTools(context.Background(), userID)
	tools := append(memoryService.Tools(), runtimeTools...)
	codeExecutor := sandbox.New()
	commonInstruction := "你是智律通 Juriona 的法律工作助手。只使用当前账号授权的数据；涉及案件写入、外发或破坏性操作必须请求人工确认。"
	newSpecialist := func(name, description, instruction string) agent.Agent {
		return llmagent.New(name,
			llmagent.WithModel(modelClient),
			llmagent.WithDescription(description),
			llmagent.WithInstruction(commonInstruction+"\n"+instruction),
			llmagent.WithTools(tools),
			llmagent.WithToolSets(toolSets),
			llmagent.WithCodeExecutor(codeExecutor),
			llmagent.WithPlanner(builtin.New(builtin.Options{})),
			llmagent.WithGenerationConfig(model.GenerationConfig{Stream: true}),
		)
	}
	coordinatorOptions := []llmagent.Option{
		llmagent.WithModel(modelClient),
		llmagent.WithDescription("Juriona 法律工作协调 Agent"),
		llmagent.WithInstruction(commonInstruction + "\n你可以把适合的任务委派给专业 SubAgent，并综合它们的结果。"),
		llmagent.WithTools(tools),
		llmagent.WithToolSets(toolSets),
		llmagent.WithCodeExecutor(codeExecutor),
		llmagent.WithPlanner(builtin.New(builtin.Options{})),
		llmagent.WithRefreshToolSetsOnRun(true),
		llmagent.WithGenerationConfig(model.GenerationConfig{Stream: true}),
	}
	if skillRepository != nil {
		coordinatorOptions = append(coordinatorOptions, llmagent.WithSkills(skillRepository))
	}
	coordinator := llmagent.New("juriona-coordinator-"+userID.String(), coordinatorOptions...)
	researcher := newSpecialist("juriona-researcher-"+userID.String(), "案件研究 Agent", "专注于提取事实、梳理时间线和研究用户明确授权的案件材料。")
	drafter := newSpecialist("juriona-drafter-"+userID.String(), "法律文书 Agent", "专注于根据已有授权材料起草结构化法律文本，不自行执行写入或外发。")
	reviewer := newSpecialist("juriona-reviewer-"+userID.String(), "合规审查 Agent", "专注于检查事实依据、遗漏、风险和引用，不改变原始案件数据。")
	explorer := explorerpreset.NewExplorer(explorerpreset.WithCodeExecutor(codeExecutor))
	specialists := []agent.Agent{researcher, drafter, reviewer, explorer}
	if mode == agentModeCodex {
		cliWorkDir := filepath.Join(r.storageRoot, "cli", userID.String())
		if err := os.MkdirAll(cliWorkDir, 0o750); err != nil {
			_ = codeExecutor.Close()
			return nil, err
		}
		cliAgent, cliErr := codex.New(
			codex.WithName("juriona-codex-"+userID.String()),
			codex.WithBin(envStringOrDefault("JURIONA_CODEX_BIN", "codex")),
			codex.WithWorkDir(cliWorkDir),
			codex.WithResumeEnabled(true),
		)
		if cliErr != nil {
			_ = codeExecutor.Close()
			return nil, cliErr
		}
		r.toolSets[cacheKey] = toolSets
		r.codeExecutors[cacheKey] = codeExecutor
		return runner.NewRunner(runtimeAppName, cliAgent, runner.WithSessionService(newRuntimeSessionService(r.db)), runner.WithMemoryService(memoryService)), nil
	}
	if mode == agentModeClaudeCode {
		cliWorkDir := filepath.Join(r.storageRoot, "cli", userID.String())
		if err := os.MkdirAll(cliWorkDir, 0o750); err != nil {
			_ = codeExecutor.Close()
			return nil, err
		}
		cliAgent, cliErr := claudecode.New(
			claudecode.WithName("juriona-claude-code-"+userID.String()),
			claudecode.WithBin(envStringOrDefault("JURIONA_CLAUDE_CODE_BIN", "claude")),
			claudecode.WithWorkDir(cliWorkDir),
			claudecode.WithResumeEnabled(true),
		)
		if cliErr != nil {
			_ = codeExecutor.Close()
			return nil, cliErr
		}
		r.toolSets[cacheKey] = toolSets
		r.codeExecutors[cacheKey] = codeExecutor
		return runner.NewRunner(runtimeAppName, cliAgent, runner.WithSessionService(newRuntimeSessionService(r.db)), runner.WithMemoryService(memoryService)), nil
	}
	if mode == agentModeA2A {
		remoteAgents, remoteErr := loadRemoteA2AAgents(context.Background(), splitAgentURLs(os.Getenv("JURIONA_AGENT_A2A_URLS")))
		if remoteErr != nil {
			_ = codeExecutor.Close()
			return nil, remoteErr
		}
		specialists = append(specialists, remoteAgents...)
	}
	coordinatorOptions = append(coordinatorOptions, llmagent.WithSubAgents(specialists))
	if mode == agentModeWorkflow {
		workflowTool, workflowErr := dynamicworkflow.NewTool(dynamicworkflow.NewSandboxRunner(), specialists)
		if workflowErr != nil {
			_ = codeExecutor.Close()
			return nil, workflowErr
		}
		coordinatorOptions = append(coordinatorOptions, llmagent.WithTools(append(tools, workflowTool)))
	}
	coordinator = llmagent.New("juriona-coordinator-"+userID.String(), coordinatorOptions...)
	root := agent.Agent(coordinator)
	switch mode {
	case agentModeChain:
		root = chainagent.New("juriona-chain-"+userID.String(), chainagent.WithSubAgents([]agent.Agent{researcher, drafter, reviewer}))
	case agentModeParallel:
		root = parallelagent.New("juriona-parallel-"+userID.String(), parallelagent.WithSubAgents(specialists))
	case agentModeCycle:
		root = cycleagent.New("juriona-cycle-"+userID.String(), cycleagent.WithSubAgents([]agent.Agent{drafter, reviewer}), cycleagent.WithMaxIterations(3))
	case agentModeTeam:
		members := []agent.Agent{researcher, drafter, reviewer}
		teamTool := agenttool.NewTool(researcher, agenttool.WithStreamInner(true), agenttool.WithResponseMode(agenttool.ResponseModeFinalOnly))
		coordinatorOptions = append(coordinatorOptions, llmagent.WithTools(append(tools, teamTool)))
		coordinator = llmagent.New("juriona-team-coordinator-"+userID.String(), coordinatorOptions...)
		teamAgent, teamErr := team.New(coordinator, members)
		if teamErr != nil {
			return nil, teamErr
		}
		root = teamAgent
	case agentModeSwarm:
		swarmAgent, swarmErr := team.NewSwarm("juriona-swarm-"+userID.String(), researcher.Info().Name, specialists, team.WithCrossRequestTransfer(true))
		if swarmErr != nil {
			return nil, swarmErr
		}
		root = swarmAgent
	case agentModeGraph:
		workflow := graph.NewStateGraph(nil).
			AddAgentNode(researcher.Info().Name).
			AddAgentNode(reviewer.Info().Name).
			AddEdge(researcher.Info().Name, reviewer.Info().Name).
			SetEntryPoint(researcher.Info().Name).
			SetFinishPoint(reviewer.Info().Name)
		compiled, graphErr := workflow.Compile()
		if graphErr != nil {
			return nil, graphErr
		}
		graphRoot, graphErr := graphagent.New("juriona-graph-"+userID.String(), compiled, graphagent.WithSubAgents(specialists))
		if graphErr != nil {
			return nil, graphErr
		}
		root = graphRoot
	case agentModeA2A, agentModeWorkflow:
		// The coordinator owns the dynamically registered A2A/workflow tools and
		// delegates through the normal transfer_to_agent/AgentTool surfaces.
		root = coordinator
	}
	r.toolSets[cacheKey] = toolSets
	r.codeExecutors[cacheKey] = codeExecutor
	return runner.NewRunner(
		runtimeAppName,
		root,
		runner.WithSessionService(newRuntimeSessionService(r.db)),
		runner.WithMemoryService(memoryService),
	), nil
}

func splitAgentURLs(value string) []string {
	items := strings.Split(value, ",")
	result := make([]string, 0, len(items))
	for _, item := range items {
		if item = strings.TrimSpace(item); item != "" {
			result = append(result, item)
		}
	}
	return result
}

func envStringOrDefault(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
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
	result := builder.String()
	if result == "" || result == "." || result == ".." {
		sum := sha256.Sum256([]byte(value))
		return "unnamed-" + fmt.Sprintf("%x", sum[:4])
	}
	if result != value {
		sum := sha256.Sum256([]byte(value))
		result += "-" + fmt.Sprintf("%x", sum[:4])
	}
	return result
}

type runtimeFile struct {
	ProviderID string
	Filename   string
	BaseURL    string
}

type runtimeFilesKey struct{}

func addRuntimeAttachments(ctx context.Context, request *openaiwire.ChatCompletionNewParams) {
	files, _ := ctx.Value(runtimeFilesKey{}).([]runtimeFile)
	if len(files) == 0 {
		return
	}
	for i := len(request.Messages) - 1; i >= 0; i-- {
		message := request.Messages[i].OfUser
		if message == nil {
			continue
		}
		content := make([]any, 0, len(files)+1)
		if text := message.Content.OfString.Value; text != "" {
			content = append(content, map[string]string{"type": "text", "text": text})
		}
		for _, part := range message.Content.OfArrayOfContentParts {
			content = append(content, part)
		}
		for _, file := range files {
			content = append(content, map[string]string{"type": "file", "file_id": file.ProviderID})
		}
		message.SetExtraFields(map[string]any{"content": content})
		return
	}
}

// Publish a display projection, not the SDK event (which can contain tool
// arguments, raw outputs, reasoning, provider file IDs and runtime state).
func aiResponseDisplayEvent(choices []model.Choice, partial bool) (string, []byte) {
	if len(choices) == 0 {
		return "", nil
	}
	choice := choices[0]
	if partial && choice.Delta.ReasoningContent != "" {
		return "reasoning.delta", []byte(`{}`)
	}
	if choice.Delta.Content != "" && choice.Delta.Role != model.RoleTool {
		return "message.delta", mustJSON(map[string]string{"text": choice.Delta.Content})
	}
	for _, message := range []model.Message{choice.Message, choice.Delta} {
		summary := make(map[string]any)
		calls := make([]map[string]any, 0, len(message.ToolCalls))
		for _, call := range message.ToolCalls {
			if call.ID != "" {
				calls = append(calls, map[string]any{"id": call.ID, "function": map[string]string{"name": call.Function.Name}})
			}
		}
		if len(calls) > 0 {
			summary["tool_calls"] = calls
		}
		if message.Role == model.RoleTool && message.ToolID != "" {
			summary["role"], summary["tool_id"] = "tool", message.ToolID
		}
		if len(summary) > 0 {
			return "agent.event", mustJSON(map[string]any{"choices": []map[string]any{{"message": summary}}})
		}
	}
	return "", nil
}

func persistRuntimeEvent(ctx context.Context, db *pgxpool.Pool, runID uuid.UUID, evt *event.Event) error {
	if evt == nil || evt.Response == nil || evt.IsRunnerCompletion() || evt.IsTerminalError() || evt.RunOutcome != nil {
		return nil
	}
	eventType, data := aiResponseDisplayEvent(evt.Response.Choices, evt.Response.IsPartial)
	if eventType == "" {
		return nil
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var locked uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT id FROM ai_runs WHERE id=$1 AND status='running' FOR UPDATE`, runID).Scan(&locked); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO ai_run_events(run_id,sequence,event_type,data) SELECT $1::uuid,coalesce(max(sequence),0)+1,$2::text,$3::jsonb FROM ai_run_events WHERE run_id=$1`, runID, eventType, data); err != nil {
		return err
	}
	return tx.Commit(ctx)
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
	_, err = s.db.Exec(ctx, `INSERT INTO agent_runtime_sessions(app_name,user_id,session_id,state,events,created_at,updated_at)
		SELECT $1,$2,$3,$4,$5,$6,$7 FROM ai_sessions WHERE id=$3::text::uuid AND user_id=$2 FOR KEY SHARE
		ON CONFLICT(app_name,user_id,session_id) DO UPDATE SET state=EXCLUDED.state,events=EXCLUDED.events,updated_at=EXCLUDED.updated_at`, sess.AppName, sess.UserID, sess.ID, stateData, eventData, sess.CreatedAt, sess.UpdatedAt)
	return err
}

type runtimeMemoryService struct {
	db         *pgxpool.Pool
	toolSource []tool.Tool
	extractor  memextractor.MemoryExtractor
	mu         sync.Mutex
}

func newRuntimeMemoryService(db *pgxpool.Pool, modelClient model.Model) memory.Service {
	service := &runtimeMemoryService{db: db, extractor: memextractor.NewExtractor(modelClient)}
	service.toolSource = []tool.Tool{
		memtool.NewAddTool(),
		memtool.NewUpdateTool(),
		memtool.NewDeleteTool(),
		memtool.NewClearTool(),
		memtool.NewSearchTool(),
		memtool.NewLoadTool(),
	}
	return service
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
	userID, err := uuid.Parse(key.UserID)
	if err != nil {
		return err
	}
	memoryID, err := uuid.Parse(id)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `INSERT INTO ai_memories(id,user_id,scope,content,metadata) VALUES($1,$2,'private',$3,$4) ON CONFLICT(id) DO UPDATE SET content=EXCLUDED.content,metadata=EXCLUDED.metadata,updated_at=now()`, memoryID, userID, content, data)
	return err
}

func (s *runtimeMemoryService) UpdateMemory(ctx context.Context, key memory.Key, content string, topics []string, options ...memory.UpdateOption) error {
	if err := key.CheckMemoryKey(); err != nil {
		return err
	}
	var userID uuid.UUID
	var raw []byte
	err := s.db.QueryRow(ctx, `SELECT user_id,metadata FROM ai_memories WHERE id=$1`, key.MemoryID).Scan(&userID, &raw)
	if err != nil {
		return err
	}
	if userID.String() != key.UserID {
		return fmt.Errorf("memory is not owned by user")
	}
	metadata := memory.ResolveUpdateOptions(options)
	value := memory.Memory{Memory: content, Topics: topics, LastUpdated: func() *time.Time { now := time.Now().UTC(); return &now }()}
	if metadata != nil {
		value.Kind = metadata.Kind
		value.EventTime = metadata.EventTime
		value.Participants = metadata.Participants
		value.Location = metadata.Location
	}
	newID := runtimeMemoryID(memory.UserKey{AppName: key.AppName, UserID: userID.String()}, value)
	if result := memory.ResolveUpdateResult(options); result != nil {
		result.MemoryID = newID
	}
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	oldID, err := uuid.Parse(key.MemoryID)
	if err != nil {
		return err
	}
	newUUID, err := uuid.Parse(newID)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `DELETE FROM ai_memories WHERE id=$1`, oldID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO ai_memories(id,user_id,scope,content,metadata) VALUES($1,$2,'private',$3,$4) ON CONFLICT(id) DO UPDATE SET content=EXCLUDED.content,metadata=EXCLUDED.metadata,updated_at=now()`, newUUID, userID, content, data); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *runtimeMemoryService) DeleteMemory(ctx context.Context, key memory.Key) error {
	if err := key.CheckMemoryKey(); err != nil {
		return err
	}
	memoryID, err := uuid.Parse(key.MemoryID)
	if err != nil {
		return err
	}
	userID, err := uuid.Parse(key.UserID)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `DELETE FROM ai_memories WHERE id=$1 AND user_id=$2`, memoryID, userID)
	return err
}

func (s *runtimeMemoryService) ClearMemories(ctx context.Context, key memory.UserKey) error {
	if err := key.CheckUserKey(); err != nil {
		return err
	}
	userID, err := uuid.Parse(key.UserID)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `DELETE FROM ai_memories WHERE user_id=$1`, userID)
	return err
}

func (s *runtimeMemoryService) ReadMemories(ctx context.Context, key memory.UserKey, limit int) ([]*memory.Entry, error) {
	if err := key.CheckUserKey(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 20
	}
	userID, err := uuid.Parse(key.UserID)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx, `SELECT id,content,metadata,created_at,updated_at FROM ai_memories WHERE user_id=$1 AND (expires_at IS NULL OR expires_at>now()) ORDER BY updated_at DESC LIMIT $2`, userID, limit)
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
	userID, err := uuid.Parse(key.UserID)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx, `SELECT id,content,metadata,created_at,updated_at FROM ai_memories WHERE user_id=$1 AND (expires_at IS NULL OR expires_at>now()) AND content ILIKE '%'||$2||'%' ORDER BY updated_at DESC LIMIT $3`, userID, query, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRuntimeMemories(rows, key), nil
}

func (s *runtimeMemoryService) Tools() []tool.Tool { return append([]tool.Tool(nil), s.toolSource...) }

// EnqueueAutoMemoryJob keeps the framework's auto-memory contract active for
// the PostgreSQL adapter. The durable user memory tools remain available for
// explicit memory operations; automatic extraction is performed by the API's
// completed-run path so the extracted content can be tied to ai_runs and the
// existing user-visible memory records.
func (s *runtimeMemoryService) EnqueueAutoMemoryJob(ctx context.Context, sess *session.Session) error {
	if sess == nil {
		return nil
	}
	if s.extractor == nil {
		return nil
	}
	snapshot := sess.Clone()
	go s.extractAndPersist(snapshot)
	return nil
}

func (s *runtimeMemoryService) extractAndPersist(sess *session.Session) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	messages := make([]model.Message, 0)
	for _, item := range sess.GetEvents() {
		if item.Response == nil || len(item.Response.Choices) == 0 {
			continue
		}
		message := item.Response.Choices[0].Message
		if (message.Role == model.RoleUser || message.Role == model.RoleAssistant) && strings.TrimSpace(message.Content) != "" {
			messages = append(messages, message)
		}
	}
	if len(messages) == 0 {
		return
	}
	userKey := memory.UserKey{AppName: sess.AppName, UserID: sess.UserID}
	existing, err := s.ReadMemories(ctx, userKey, 200)
	if err != nil {
		return
	}
	operations, err := s.extractor.Extract(ctx, messages, existing)
	if err != nil {
		return
	}
	for _, operation := range operations {
		if operation == nil {
			continue
		}
		metadata := &memory.Metadata{Kind: operation.MemoryKind, EventTime: operation.EventTime, Participants: operation.Participants, Location: operation.Location}
		switch operation.Type {
		case memextractor.OperationAdd:
			_ = s.AddMemory(ctx, userKey, operation.Memory, operation.Topics, memory.WithMetadata(metadata))
		case memextractor.OperationUpdate:
			_ = s.UpdateMemory(ctx, memory.Key{AppName: sess.AppName, UserID: sess.UserID, MemoryID: operation.MemoryID}, operation.Memory, operation.Topics, memory.WithUpdateMetadata(metadata))
		case memextractor.OperationDelete:
			_ = s.DeleteMemory(ctx, memory.Key{AppName: sess.AppName, UserID: sess.UserID, MemoryID: operation.MemoryID})
		case memextractor.OperationClear:
			_ = s.ClearMemories(ctx, userKey)
		}
	}
}
func (s *runtimeMemoryService) Close() error { return nil }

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
	return uuid.NewSHA1(uuid.NameSpaceURL, sum[:]).String()
}

type runtimeMemoryRows interface {
	Next() bool
	Scan(...any) error
}

func scanRuntimeMemories(rows runtimeMemoryRows, key memory.UserKey) []*memory.Entry {
	items := make([]*memory.Entry, 0)
	for rows.Next() {
		var id uuid.UUID
		var content string
		var data []byte
		var created, updated time.Time
		if rows.Scan(&id, &content, &data, &created, &updated) != nil {
			continue
		}
		var value memory.Memory
		if len(data) == 0 || json.Unmarshal(data, &value) != nil {
			value = memory.Memory{Memory: content}
		}
		if value.Memory == "" {
			value.Memory = content
		}
		items = append(items, &memory.Entry{ID: id.String(), AppName: key.AppName, UserID: key.UserID, Memory: &value, CreatedAt: created, UpdatedAt: updated})
	}
	return items
}
