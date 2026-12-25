# 智律通 Juriona

> **v0.3.0**：新增独立的 DeepSeek 多轮聊天、登录邮箱与密码修改以及私有头像管理。详见 [更新记录](CHANGELOG.md)。
>
> **从旧版升级**：先备份数据库。新版登录和鉴权依赖迁移 `00015_user_avatar.sql`。Docker Compose 会自动运行迁移，独立部署请先运行 `juriona-migrate -command up`。具体步骤见下方「部署升级」。

Juriona 是面向律师办案场景的 Go 模块化单体后端，为 Flutter 客户端提供版本化 REST API、SSE 和异步任务接口。

## 免责声明

Juriona 的计算结果、法规检索结果和 AI 分析仅供参考，必须由具备相应资质的执业律师复核，不构成正式法律意见，也不替代法律检索、专业判断或正式法律服务。

## 本版新增接口

以下路径均以 `/api/v1` 为前缀，需要登录后使用 Bearer 令牌。

| 使用场景 | 接口 | 使用说明 |
| --- | --- | --- |
| 普通对话 | `GET/POST /ai/chats`、`PATCH/DELETE /ai/chats/{chatID}` | 管理本人会话，支持自动标题、改名和删除。 |
| 发送与回看消息 | `GET/POST /ai/chats/{chatID}/messages` | 发送时可选 JSON 或 SSE，使用本人的 DeepSeek 配置。普通聊天不读取案件材料或 Agent 记忆。 |
| 账号安全 | `PUT /me/email`、`PUT /me/password` | 提交当前密码。成功后所有设备需重新登录；更换登录邮箱不会更改收发信配置。 |
| 头像 | `GET/PUT/DELETE /me/avatar` | 仅本人可读。上传或替换 JPEG、PNG，最大 2 MiB，宽高均不超过 2048 像素。 |

请求示例与错误处理见 [Flutter 对接指南](docs/flutter.md)，完整接口见 [OpenAPI](docs/openapi.yaml)。

## 当前实现

- Go `net/http` + `chi/v5`；PostgreSQL `pgx/v5`；版本化 SQL 迁移 `goose`。
- 管理员邀请注册、登录、短期 access token、refresh token 轮换、账号停用。
- 案件、案件类型/阶段、并行办理事项的数据库模型；案件必要当事人与独立客户档案分离。
- 案件所有者授权逐案协作，协作者不能访问私人备注、独立客户档案、财务或未共享附件；撤权后服务端查询立即失效。
- 日程、待办、案件文档版本、私人与协作可见性、附件下载权限和审计记录。
- DeepSeek 默认模型配置与 SSE 运行接口；tRPC-Agent-Go v1.13 Runner 已接入，按账号隔离会话、记忆、MCP ToolSet 和 Skills 文件根目录，运行时会复查案件授权。
- tRPC-Agent-Go 编排能力已接入 AI Run 的 `agentMode`：`coordinator`、`chain`、`parallel`、`cycle`、`team`、`swarm`、`graph` 和 `workflow`。这些模式共享 Juriona 的 PostgreSQL Session、案件授权、MCP、Skills、SSE 事件和人工确认写入边界。
- Agent Runtime 使用 tRPC-Agent-Go 的 Memory Tool、自动 Memory Extractor、Planner、AgentTool、Team、Graph 和 sandbox CodeExecutor；记忆写入 `ai_memories`，与 `/me/ai-memories` 使用同一数据源。
- `agentMode=a2a` 通过可选构建标签接入官方 A2A Agent 适配器。默认离线构建不引入 A2A 协议传递依赖；完整 A2A 部署需要 `go test -tags a2a`/`go build -tags a2a` 所需的 `trpc-a2a-go` 依赖，并通过 `JURIONA_AGENT_A2A_URLS` 配置远程 Agent Card URL。
- DeepSeek Files、OCR、ASR、文档外发确认、30 天远端文件清理、文档扫描和异步任务状态已实现。
- 财务流水、财务汇总、账单、账单条目、付款记录及状态重算、法规/资讯/模板读取、诉讼费/保全费/迟延履行利息计算器、AI 写入提案、导出、邮件草稿和管理员备份恢复已实现。
- 文件扫描会校验大小、SHA-256 和内容 MIME；扫描通过前不能下载、外发、OCR 或作为邮件附件。案件撤销协作后，案件相关列表、AI、转写、外发文件和邮件草稿都会重新检查授权。
- 密钥管理器支持本地 AES-GCM 开发模式和 Vault Transit 生产模式；生产环境拒绝使用本地密钥模式。管理员可以查询密钥管理器状态并触发 Vault Transit 轮换。
- OpenAPI 3.0.3：`GET /openapi.yaml`。

### 个人设置

头像功能依赖 `00015_user_avatar.sql`，具体命令见“部署升级”一节。用户可修改昵称、更换登录邮箱、修改密码，以及上传、替换、查看和删除自己的头像。头像以重新编码的 JPEG 或 PNG 存入 PostgreSQL。更换登录邮箱和修改密码均验证当前密码并撤销全部会话；当前未验证新邮箱的收件权。邀请注册、用户 ID、业务数据归属和收发信配置保持不变。接口见 [Flutter 个人设置](docs/flutter.md#个人设置)。

### DeepSeek 纯聊天

纯聊天依赖 `00014_plain_chat.sql`，请按“部署升级”一节执行全部待应用的迁移。纯聊天无需 Worker。用户在 `/api/v1/me/ai-profile` 设置并启用自己的 DeepSeek 密钥、HTTPS 服务地址及模型。每轮由 API 读取该账号配置，直接请求 Chat Completions，开启 `safety_check.level=high`。聊天只使用此会话的文本上下文，不访问 Agent、工具、案件、文档或记忆。问答保存在 PostgreSQL，删除会话会一并删除在线库中的问答。

用登录令牌调用 `POST /api/v1/ai/chats`，请求体 `{}`。将返回的 `id` 代入 `POST /api/v1/ai/chats/{chatID}/messages`，发送 `{"message":"你好","stream":false}`。设为 `true` 即可在同一请求中接收 SSE。详见 [Flutter 对接指南](docs/flutter.md) 和 [OpenAPI](docs/openapi.yaml) 的 Chat 分组。

参考：[DeepSeek 构建 Chatbot](https://api-docs.deepseek.com/zh-cn/guides/build_a_chatbot/) · [chat-demo](https://github.com/deepseek-ai/chat-demo)。

### Agent Runtime 模式

`POST /api/v1/ai/sessions/{sessionID}/runs` 支持 `agentMode`：

- `coordinator`：带 SubAgent 委派的默认协调 Agent。
- `chain`、`parallel`、`cycle`：官方链式、并行和循环编排。
- `team`、`swarm`：官方 Team 协调与跨轮转交。
- `graph`：官方 GraphAgent 工作流，默认执行研究再审查。
- `workflow`：官方 Dynamic Workflow，使用 sandbox Python 编排已注册 SubAgent。
- `a2a`：官方远程 A2A Agent 适配器，属于可选构建模块。

所有模式共用 Juriona 的 Session、Memory、MCP、Skills、案件授权、SSE 事件和写入提案确认。默认构建覆盖除 A2A 协议传递依赖外的全部模式；需要 A2A 时使用 `go build -tags a2a ./cmd/juriona-api`，并设置 `JURIONA_AGENT_A2A_URLS`。

## 架构与模块

- HTTP：Go `net/http` + `chi/v5`，REST API 根路径为 `/api/v1`，AI 运行使用 SSE。
- 数据：PostgreSQL 17；Goose 负责版本化迁移；PostgreSQL job queue 通过 `FOR UPDATE SKIP LOCKED` 支持多个 Worker 实例。
- 进程：`juriona-api` 提供 HTTP；`juriona-worker` 独立处理导出、文件扫描、OCR、ASR、备份和恢复任务；`juriona-migrate` 执行数据库迁移。
- 业务模块：案件与协作、客户、日程/待办、文档与扫描、AI/DeepSeek、法规资讯/模板、财务/账单、邮件草稿、导出、转写、备份恢复、MCP/Skills/Memory。
- 部署：API 和 Worker 共用一个最小运行镜像；附件和备份使用独立私有卷；密钥通过环境变量或 Vault Transit/KMS 注入。

## 部署升级：迁移到 00015（必读）

**升级已有数据库时，先备份数据库，再执行迁移，确认成功后再启动新版 API 和 Worker。** 新版登录和鉴权会读取 `users.avatar`，跳过 `00015_user_avatar.sql` 可能导致登录及需要认证的请求失败。

请从新版项目根目录执行以下任一流程。迁移工具会按版本顺序补齐目标数据库尚未执行的迁移，包括 `00014_plain_chat.sql`（纯聊天）和 `00015_user_avatar.sql`（头像）。已应用的迁移不会重复执行，无需手动导入 SQL。

### 使用 Docker Compose 升级

```bash
docker compose up -d --build
docker compose ps -a migrate
docker compose logs migrate
```

Compose 会先运行 `migrate`，成功后才启动依赖它的新版服务。确认 `migrate` 的退出码为 `0`；一次性迁移容器显示 `Exited (0)` 属于正常情况。若失败，请查看日志并修复后重试，保留现有数据库和密钥卷。

### 本机或独立部署

加载与目标 API 相同的数据库配置（`JURIONA_DATABASE_URL`，如使用密码文件还需 `JURIONA_DATABASE_PASSWORD_FILE`），确认连接的是待升级的数据库。

```bash
go run ./cmd/juriona-migrate -command up
go run ./cmd/juriona-migrate -command status
```

确认 `up` 成功，且 `status` 中 `00015_user_avatar.sql` 已显示应用时间。如果使用预编译程序，将 `go run ./cmd/juriona-migrate` 替换为 `juriona-migrate`，并确保部署目录中包含新版 `db/migrations/`。

### 升级后验证

在目标数据库执行以下只读查询，应返回一行 `bytea`。如果没有结果，请检查数据库连接和迁移日志。

```sql
SELECT data_type
FROM information_schema.columns
WHERE table_schema = current_schema()
  AND table_name = 'users' AND column_name = 'avatar';
```

## 本地运行

需要 Go 1.23+ 和 PostgreSQL 17+。数据库迁移工具和依赖由 Go Modules 管理；本仓库不会在开发阶段把密钥写入文件。

```bash
cp .env.example .env
# 编辑 .env，至少设置 JURIONA_DATABASE_URL 和 JURIONA_ENCRYPTION_KEY。
set -a; . ./.env; set +a
go mod tidy
go run ./cmd/juriona-migrate -command up
go run ./cmd/juriona-api # 默认监听 :9852；可用 JURIONA_HTTP_ADDR 覆盖
# 另开终端并加载同一个 .env 后运行：
go run ./cmd/juriona-worker
```

首次管理员账号通过受控 bootstrap 命令创建，不提供公开注册入口：

```bash
JURIONA_DATABASE_URL="$JURIONA_DATABASE_URL" \
  go run ./cmd/juriona-admin -email admin@example.com -password 'CHANGE_ME_ADMIN_PASSWORD'
```

使用 Docker Compose 自动生成的数据库密码时，在 Compose 网络内运行 bootstrap 命令，容器会读取 secrets 卷中的密码文件：

```bash
docker compose run --rm --entrypoint /usr/local/bin/juriona-admin api \
  -email admin@example.com -password 'CHANGE_ME_ADMIN_PASSWORD'
```

管理员邀请接口为 `POST /api/v1/admin/invitations`。

## Docker Compose

```bash
cp .env.example .env
# 首次启动时 Compose 会自动生成并持久化 PostgreSQL 密码和本地加密密钥。
# 如使用 Vault Transit，可在 .env 中设置 JURIONA_SECRET_MANAGER=vault 及 Vault 参数。
docker compose up -d --build
docker compose ps
```

首次启动空的 `juriona-secrets` 卷时，`secrets-init` 服务会自动生成并持久化 PostgreSQL 密码和本地加密密钥。随后 PostgreSQL 官方镜像会创建数据库和用户，`migrate` 服务会自动执行数据库结构迁移，迁移成功后 API 和 Worker 才会启动。以后执行同一条 `docker compose up -d --build` 即可复用已有数据库和密钥。

Compose 默认 API 地址为 `http://localhost:9852`，健康检查为 `/healthz`，OpenAPI 为 `/openapi.yaml`，文档页面为 `/docs`。`JURIONA_HTTP_PORT` 可以覆盖宿主机映射端口；容器内部服务端口保持 `9852`。Worker 不监听 HTTP 端口。

卷说明：

- `postgres-data`：PostgreSQL 数据库卷。
- `attachment-data`：案件附件和转写原始文件私有卷。
- `backup-data`：加密备份产物私有卷。生产部署应将其替换为受控、独立的备份存储，并独立保管 Vault/KMS 密钥。

停止服务但保留数据：`docker compose down`。删除数据库和附件数据是破坏性操作，应明确执行 `docker compose down -v`。

## 邮件大小限制

发送附件请先创建邮件草稿，再添加已通过扫描且有权下载的文档版本。`POST /api/v1/mail/messages/send` 仅发送纯文本。普通文档上传上限与下列两项独立，均以字节配置，修改后重启 API（Compose 需重新创建 API 容器）。

| 变量 | 默认值 | 检查时机 |
| --- | --- | --- |
| `JURIONA_MAX_MAIL_ATTACHMENT_BYTES` | 20971520（20 MiB） | 添加附件时按文档版本去重合计，发送前复核实际文件 |
| `JURIONA_MAX_MAIL_MESSAGE_BYTES` | 29360128（28 MiB） | 发送前计算完整邮件，含头部、正文、MIME 边界、Base64 编码与换行 |

超限返回 HTTP 413。`MAIL_ATTACHMENTS_TOO_LARGE` 表示附件合计过大，`MAIL_MESSAGE_TOO_LARGE` 表示编码后邮件过大，`MAIL_PROVIDER_SIZE_LIMIT` 表示 SMTP 服务商的大小限制。服务商限制可能更低。草稿超限后保留，缩短正文或另建草稿分批添加附件后再发送。

## API 约定

- Bearer access token 不透明且短期有效；refresh token 轮换并可撤销。
- DeepSeek API Key、邮箱授权码和 MCP 配置只通过账号设置接口写入密文；开发环境可使用 `JURIONA_SECRET_MANAGER=local` 和 `JURIONA_ENCRYPTION_KEY`，生产必须使用 `JURIONA_SECRET_MANAGER=vault`、Vault Transit（`VAULT_ADDR`、`VAULT_TOKEN`、`VAULT_TRANSIT_KEY`）或其他 KMS 实现，且不得把密钥放入镜像。
- 错误响应为 Problem JSON 风格，含稳定 `code` 和 `requestId`。
- 时间使用 RFC 3339；日期使用 `YYYY-MM-DD`；金额接口预留为字符串，不使用浮点数。
- 列表响应使用 `{items, total?, nextCursor?}`。
- 附件上传为 `multipart/form-data`，下载接口每次重新鉴权并使用 `Cache-Control: no-store`。
- AI SSE 事件：`run.started`、`agent.event`、`reasoning.delta`、`message.delta`、`run.completed`。流结束后请查询运行详情确认成功、失败或取消。
- 案件材料外发必须使用明确确认字段；`approved_documents` 仅允许使用当前授权且扫描通过的文档。

## 尚未完成的生产门槛

1. 生产环境仍需配置 KMS/Vault Transit、独立备份密钥保管和真实恢复演练；本地恢复接口当前保持隔离验证模式，生产数据库切换审批接口明确拒绝执行切换。
2. 需要真实邮箱授权码、DeepSeek API Key 和 MCP 服务做供应商联调；没有这些凭据时相关任务会按受控失败返回。
3. 真实邮箱、DeepSeek Files/OCR/ASR 和 MCP 服务仍需在目标网络环境完成供应商联调；本机回归使用受控 mock 或受控失败路径。

## API 文档

- 健康检查：`http://localhost:9852/healthz`
- OpenAPI：`http://localhost:9852/openapi.yaml`
- Swagger/静态文档页面：`http://localhost:9852/docs`
