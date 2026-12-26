# Flutter 对接指南

## 开发环境启动

仓库根目录提供 `.env.example`。本机运行时，复制为 `.env`，在文件中设置 `JURIONA_DATABASE_URL` 和稳定的 `JURIONA_ENCRYPTION_KEY`；加密密钥变更会导致此前保存的邮箱、AI 等凭据无法解密。启动前将配置导入各终端环境（Bash：`set -a; . ./.env; set +a`）。

Docker Compose 默认会在 `juriona-secrets` 卷中生成并复用数据库密码和本地加密密钥，`.env` 中的本机数据库 URL 不会用于容器间连接。

## 地址与认证

- API 根路径：`http://localhost:9852/api/v1`（生产环境替换为实际域名；OpenAPI 的相对 server 也支持反向代理部署）。
- 登录：`POST /auth/login`，返回不透明 `accessToken`、`refreshToken` 和过期时间。
- access token 建议保存到 `flutter_secure_storage`；refresh token 只保存到系统安全存储。
- access token 失效时只允许一个请求执行 `POST /auth/refresh`，其余请求等待轮换结果。刷新失败时清除本地会话并回到登录页。
- 退出：`POST /auth/logout`。账号停用、refresh token 重放或管理员撤销会话后，服务端返回 `401`。
- 需要认证的请求使用 `Authorization: Bearer <accessToken>`；不要把 token 放到 URL、日志或错误上报内容中。
- 建议所有请求携带客户端生成的 `X-Request-ID`，值应为 1–128 字节且不含 ASCII 控制字符。缺失或无效时服务端生成 UUID，以响应头为准。

## 个人设置

以下路径相对于 `/api/v1`，都需要当前账号的 Bearer token。通过 HTTPS 提交凭据，关闭请求体日志。邀请注册流程保持不变。

- 昵称：`PATCH /me` 提交 `{"displayName":"新昵称"}`。登录、注册、刷新令牌响应中的 `user` 和 `GET/PATCH /me` 返回的用户对象均包含 `hasAvatar`。
- 更换登录邮箱：`PUT /me/email` 提交 `{"email":"new@example.org","currentPassword":"当前密码"}`。请让用户核对新地址，最长 254 字节。当前仅验证密码与邮箱格式，未验证新邮箱的收件权。`400 EMAIL_UNCHANGED` 表示地址未变，`400 INVALID_MAIL_ADDRESS` 表示格式错误，`409 EMAIL_ALREADY_EXISTS` 表示地址已占用。此操作不改变 `/me/mail-profile` 的收发信邮箱。
- 修改密码：`PUT /me/password` 提交 `{"currentPassword":"当前密码","newPassword":"用户输入的新密码"}`。新密码至少 10 个字符，不能全为空白或与旧密码相同，否则返回 `400 INVALID_PASSWORD`。
- 这两项敏感操作返回 `403 INVALID_CURRENT_PASSWORD` 时提示重新输入当前密码。成功均返回 `204`（空响应体），所有设备的 access token 和 refresh token 立即失效。清除本地令牌并返回登录页，使用更新后的凭据重新登录。
- 头像：使用 `PUT /me/avatar` 提交 `multipart/form-data`，只传文件字段 `file`；首次上传与替换共用同一接口。可用 Dio `FormData.fromMap({'file': await MultipartFile.fromFile(path)})`。支持 JPEG、PNG，宽高各不超过 2048 像素，原图和重新编码结果各不超过 2 MiB。`413 FILE_TOO_LARGE` 提示压缩，`415 INVALID_AVATAR` 提示重新选择图片。失败保留原头像。
- 上传成功返回 `204`，重新请求 `GET /me/avatar`，以 `ResponseType.bytes` 读取图片并用 `Image.memory` 显示。头像仅本人可见，避免跨账号缓存。`hasAvatar=false` 或 `404 AVATAR_NOT_FOUND` 时显示默认头像。`DELETE /me/avatar` 清除头像，返回 `204`。

## 统一响应

成功响应使用 JSON；列表响应通常为：

```json
{"items": [], "total": 0, "nextCursor": null}
```

错误响应使用 Problem JSON 风格：

```json
{
  "status": 404,
  "code": "RESOURCE_NOT_FOUND",
  "message": "case not found",
  "requestId": "..."
}
```

客户端不要把 `403` 或 `404` 转换为“资源存在但被隐藏”的额外提示。案件越权统一按资源不可见处理。

## 推荐 Flutter 网络层

建议使用 Dio 或 `package:http` 封装一个 `JurionaClient`，集中处理：

1. Base URL、Bearer token 和 `X-Request-ID`。
2. `401` 时单飞执行 refresh token 轮换，其他请求等待结果。
3. `Problem JSON` 转换为统一 `ApiException(status, code, message, requestId)`。
4. `202` 异步任务的退避轮询；网络超时后先查询原资源 ID，不要直接重复创建。
5. multipart 上传、SSE 连接和二进制下载。

不要在 Flutter model 中使用 `double` 保存金额；金额字段全部保留为 `String`，需要计算时使用 decimal/big-int 方案。

## 时间、日期、金额和并发

- 时间点：RFC 3339，例如 `2026-12-19T10:00:00Z`。
- 日期：`YYYY-MM-DD`。
- 金额接口使用字符串金额和货币，不用 Dart `double` 做金额计算。
- 网络超时后的写操作先查询原资源状态；当前 API 不会把 `Idempotency-Key` 作为业务幂等保证，客户端不要因为超时直接重复创建。

## 资源接口速查

下表相对于 `/api/v1`。只有登录、刷新和邀请注册允许匿名访问；其余接口都需要 Bearer token。`/admin/*`、`/backups` 和 `/restores` 还要求管理员角色。站点根路径下的 `GET /healthz`、`GET /docs`、`GET /docs/` 和 `GET /openapi.yaml` 无需认证。

| 模块 | 接口 |
| --- | --- |
| 认证与账号 | `POST /auth/login`、`POST /auth/refresh`、`POST /auth/register`、`POST /auth/logout`、`GET/PATCH /me` |
| 个人设置 | `PUT /me/email`、`PUT /me/password`、`GET/PUT/DELETE /me/avatar` |
| 工作台 | `GET /dashboard`、`GET /search` |
| 案件 | `GET/POST /cases`、`GET/PATCH /cases/{caseID}`、`POST /cases/{caseID}/close`、`GET /cases/{caseID}/print` |
| 事项与当事人 | `GET/POST /cases/{caseID}/matters`、`PATCH /cases/{caseID}/matters/{matterID}`、`GET/POST /cases/{caseID}/parties`、`PATCH /cases/{caseID}/parties/{partyID}` |
| 协作 | `GET/POST /cases/{caseID}/collaborators`、`DELETE /cases/{caseID}/collaborators/{userID}` |
| 客户 | `GET/POST /clients`、`GET/PATCH /clients/{clientID}` |
| 日程与待办 | `GET/POST /calendar-events`、`PATCH /calendar-events/{eventID}`、`GET/POST /tasks`、`PATCH /tasks/{taskID}` |
| 文档 | `GET/POST /cases/{caseID}/documents`、`GET/PATCH /documents/{documentID}`、`POST /documents/{documentID}/versions`、`GET /documents/{documentID}/content` |
| 纯聊天 | `GET/POST /ai/chats`、`PATCH/DELETE /ai/chats/{chatID}`、`GET/POST /ai/chats/{chatID}/messages` |
| Agent 会话与运行 | `GET/POST /ai/sessions`、`POST /ai/sessions/{sessionID}/runs`、`GET /ai/runs/{runID}`、`GET /ai/runs/{runID}/events`、`POST /ai/runs/{runID}/cancel` |
| AI 配置与记忆 | `GET/PUT /me/ai-profile`、`GET/POST /me/ai-memories`、`DELETE /me/ai-memories/{memoryID}` |
| 邮箱 | `GET/PUT/DELETE /me/mail-profile`、`GET /mail/messages`、`GET /mail/messages/{sequence}`、`POST /mail/messages/send` |
| 邮件草稿 | `GET/POST /mail/drafts`、`PATCH /mail/drafts/{draftID}`、`POST /mail/drafts/{draftID}/attachments`、`POST /mail/drafts/{draftID}/send`、`POST /mail/drafts/{draftID}/resolve-sent` |
| 冲突检查 | `POST /conflict-checks` |
| 财务 | `GET/POST /financial-entries`、`PATCH /financial-entries/{entryID}`、`GET /finance/summary` |
| 账单 | `GET/POST /bills`、`GET/PATCH /bills/{billID}` |
| 账单条目 | `GET/POST /bills/{billID}/items`、`PATCH/DELETE /bills/{billID}/items/{itemID}` |
| 账单付款 | `GET/POST /bills/{billID}/payments`、`DELETE /bills/{billID}/payments/{paymentID}` |
| 法规 | `GET /laws`、`GET /laws/{lawID}`、`GET/POST /cases/{caseID}/law-links` |
| 资讯与模板 | `GET /news`、`GET /templates`、`GET /templates/{templateID}` |
| 计算器 | `POST /calculators/{kind}/calculate` |
| 作业与导出 | `GET/POST /exports`、`GET /exports/{exportID}`、`GET /exports/{exportID}/content`、`GET /jobs/{jobID}` |
| 转写 | `GET/POST /transcriptions`、`GET/PATCH /transcriptions/{transcriptionID}`、`POST /transcriptions/{transcriptionID}/save` |
| AI 提案 | `GET/POST /ai/write-proposals`、`POST /ai/write-proposals/{proposalID}/confirm` |
| MCP 与 Skills | `GET /me/mcp-configs`、`PUT/DELETE /me/mcp-configs/{name}`、`GET /me/skill-configs`、`PUT/DELETE /me/skill-configs/{name}` |
| AI 文档 | `POST /ai/documents/{documentID}/external-file`、`GET /ai/external-files`、`POST /ai/documents/{documentID}/ocr`、`GET /ai/document-jobs/{jobID}`、`DELETE /ai/external-files/{fileID}` |
| 管理员：备份与恢复 | `GET /backups`、`GET /restores`、`POST /admin/backups`、`GET /admin/backups/{backupID}`、`POST /admin/restores`、`GET /admin/restores/{restoreID}`、`POST /admin/restores/{restoreID}/approve` |
| 管理员：用户 | `POST /admin/invitations`、`GET /admin/users`、`PATCH /admin/users/{userID}/status`、`GET /admin/audit-events` |
| 管理员：密钥 | `GET /admin/security/key`、`POST /admin/security/key/rotate` |

- `GET /search`、`GET /laws`、`GET /templates` 支持 `q`；`GET /cases` 支持 `q` 和 `status`。`GET /news` 可按 `date`（YYYY-MM-DD）筛选。
- 更新案件、客户时可只提交变化的字段，例如 `PATCH /cases/{caseID}` 发送 `{"stage":"intake"}`。省略字段保留原值；案件标题和客户名称不能改成空白。注册、邀请及填写客户邮箱时使用单个邮箱地址。
- `POST /conflict-checks` 提交 `names` 数组和可选的 `caseId`。清理空白和重复项后，至少保留一个姓名。
- 日程使用 `startsAt`、`endsAt` 和 `dueDate`，待办使用 `dueAt`。更新日程时也会结合原有时间校验，结束早于开始返回 `400 INVALID_TIME_RANGE`。
- 计算器 `kind` 为 `litigation_fee`、`preservation_fee` 时提交 `amount`；`delay_interest` 提交 `principal`、`startDate`、`endDate`。

请求字段与常见响应见 `GET /openapi.yaml`；可直接导入 Swagger UI、Postman 或 OpenAPI Generator。

## 文件上传与下载

案件文档使用 `multipart/form-data`：字段包括 `file`、`title`、`visibility` 和 `downloadAllowed`。

- 首次上传返回 `id`，新增版本返回 `documentId`。两者还返回 `versionId`、`size`、`sha256`、`scanStatus: pending` 和 `scanJobId`。用 `scanJobId` 查询 `GET /jobs/{jobID}`，再刷新案件文档列表，检查 `latestVersion.scanStatus`。
- 下载必须请求 `/documents/{documentID}/content`，不要把 URL 长期缓存。
- 服务端每次检查当前案件授权；响应 `Cache-Control: no-store`。
- 文件扫描未通过前，客户端不应提供预览或下载入口。

## 纯聊天（DeepSeek）

所有请求使用 Juriona 的 Bearer token。每个账号在设置页通过 HTTPS `PUT /me/ai-profile` 配置自己的 `apiKey`、`baseUrl`（如 `https://api.deepseek.com`）、`model`（如 `deepseek-flash`）、`thinkingDefault` 和 `enabled: true`。`GET /me/ai-profile` 不回传密钥。普通对话的临时附件、公开搜索和 Agent 会话管理见[移动端 AI 接口](ai-mobile.md)。发送消息时不要传入密钥、用户 ID、角色历史、案件或自定义工具。

1. `POST /ai/chats` 发送 `{}` 或 `{"title":"合同咨询"}`，从 `201` 响应取 `id`。空标题在首次成功时采用提问前 40 个字符（合并空白）。
2. `POST /ai/chats/{chatID}/messages` 发送 `{"message":"如何区分定金和订金？","thinking":"none"}`。默认返回 `200` JSON，读取 `answer`；`finishReason=length` 表示回答达到长度上限。`thinking` 可选 `none`、`low`、`high`、`max`，省略沿用账号默认值。仅保存和展示回答正文。
3. 追问时向同一地址发送 `{"message":"给我一个例子。","stream":true}`。Dio 设置 `ResponseType.stream`，按响应 Content-Type 分流。SSE 直接来自本次 POST，用连续 UTF-8 解码器和行解析器按空行分帧，解析 `data` JSON。`chat.started` 返回 `chatId`、`model`，逐个拼接 `message.delta.text`；`chat.completed` 返回 `turn`、`finishReason`、`createdAt`，表示本轮已入库。`chat.failed` 返回 `code`、`requestId`，丢弃本轮临时输出；`CHAT_REFUSED` 显示拒答提示。用户可取消 HTTP 请求停止生成。聊天不支持 Last-Event-ID 重放，断线后先刷新历史，避免重复计费。
4. `GET /ai/chats/{chatID}/messages?after=0&limit=20` 返回 `chat`、`items`、`hasMore`。每项与非流式响应相同，含 `turn`、`question`、`answer`、`model`、`finishReason`、`createdAt`。升序分页时用最后一项的 `turn` 作为下一页 `after`。`GET /ai/chats?offset=0&limit=20` 优先返回置顶会话，其余按更新时间倒序。两处 `limit` 均为 1–50，默认 20。
5. `PATCH /ai/chats/{chatID}` 发送 `{"title":"新标题"}`（非空，最多 120 字符），或 `{"pinned":true}` / `{"pinned":false}` 切换置顶；`DELETE /ai/chats/{chatID}` 永久删除会话和历史，成功返回 `204`。

同一会话一次只生成一条回复，`busy=true` 时禁用发送。`409 CHAT_BUSY` 请稍后刷新；`409 CHAT_PROFILE_REQUIRED` 或 `CHAT_PROFILE_INVALID` 引导检查设置；`502 CHAT_KEY_REJECTED` 或 `CHAT_BALANCE_REQUIRED` 检查供应商密钥或余额；`429` 请退避。流开始前的错误是 JSON，流开始后检查失败事件。单条提问最多 64 KiB。每次请求将本轮提问和最近最多 32 轮完整问答（合计 256 KiB，按 UTF-8 字节计）发往当前配置的服务，切换服务地址前请注意历史内容。只有账号本人可查阅；服务端以明文保存问答，请勿粘贴未经授权的案件材料。输出需标记 AI 生成，供律师复核。

## Agent 运行 SSE

1. `POST /ai/sessions/{sessionID}/runs` 返回 `202` 和 `runId`、`jobId`、`status: queued`、`agentMode`、`eventsUrl`。需启动 Worker 处理队列。`runId` 用于状态、事件和取消；`jobId` 用于通用作业查询。`eventsUrl` 已含 `/api/v1`。省略 `thinking` 时沿用账号默认设置。
2. `GET /ai/runs/{runID}/events` 使用 `text/event-stream` 连接。
3. 事件名包括：`run.started`、`reasoning.delta`、`message.delta`、`agent.event`、`run.completed`、`run.failed`。
4. 事件有递增 `id`；断线重连时带 `Last-Event-ID`。重连前服务端重新鉴权，撤销协作后不能继续得到该案件的事件。
5. `reasoning.delta` 仅表示思考状态，`agent.event` 只返回工具名、调用 ID 和返回状态。正文使用 `message.delta.text`，收到 `run.completed` 后以 `content` 为准，并标记“AI 生成，待律师复核”。
6. `public_search` 必须显式传 `publicSearchConfirmed: true`；案件材料不会因启用搜索自动发送。
7. 连接结束时查询 `GET /ai/runs/{runID}`。失败时流可能直接关闭，不保证收到失败事件。取消生效时，运行状态为 `failed`，错误码为 `AI_CANCELLED`。

### 文档外发、OCR 与转写

- `POST /ai/documents/{documentID}/external-file` 上传文档；请求必须显式传 `confirmed: true`，`purpose` 可省略，默认 `text_recognition`（`text_recognition`、`rich_layout_recognition` 或 `user_data`）。
- `POST /ai/documents/{documentID}/ocr` 创建 OCR 异步任务，要求 `confirmed: true`，`purpose` 仅支持 `text_recognition`（默认）和 `rich_layout_recognition`；把响应的 `id` 填入 `GET /ai/document-jobs/{jobID}` 查询状态和结果，`jobId` 仅用于 `GET /jobs/{jobID}`。
- `GET /ai/external-files` 列出当前账号的 DeepSeek 文件；`DELETE /ai/external-files/{fileID}` 立即撤销远端文件并标记本地记录删除。文件默认 30 天后清理。
- `externalScope: approved_documents` 只有在 `documentsConfirmed: true`、案件授权仍有效、文档扫描通过且已存在外发文件记录时才可使用。撤销案件协作后，新的 AI 请求和运行中的事件流都会停止访问案件材料。
- `POST /transcriptions` 是 DeepSeek ASR 任务，使用 `multipart/form-data` 的 `file` 和 `confirmed=true` 字段，可附加 `caseId`（UUID）关联有权访问的案件；仅接受 WAV/Ogg Opus，最大 8 MiB。用返回的 `id` 调用 `GET /transcriptions/{transcriptionID}` 查询 `queued`、`running`、`completed` 或 `failed`。
- `POST /transcriptions/{transcriptionID}/save` 可保存到案件办理事项、日程或两者；同时传 `caseId` 和 `eventId` 时，二者必须属于同一案件。

### 邮件草稿与异步任务

- `POST /mail/drafts/{draftID}/attachments` 提交 `{"documentVersionId":"文档版本 UUID"}`。成功时返回 `attachmentBytes`（当前合计）、`attachmentLimitBytes`、`messageLimitBytes`，单位均为字节。相同版本重复添加不重复计数。发送附件需通过草稿，直接发送仅支持文本。
- HTTP 413：`MAIL_ATTACHMENTS_TOO_LARGE` 提示“附件合计超过限制，请减少或压缩附件”；`MAIL_MESSAGE_TOO_LARGE` 提示“编码后整封邮件过大，请缩短正文或拆分发送”；`MAIL_PROVIDER_SIZE_LIMIT` 提示“邮箱服务器限制了邮件大小，请减小后重试”。本地默认上限分别为 20 MiB 和 28 MiB，Base64 编码、换行和邮件头也占用空间。
- 添加超限时仅本次添加失败，发送超限时草稿恢复可编辑。需要减少已添加的附件时可另建草稿分批发送。其他 SMTP 失败按 `502 MAIL_SEND_FAILED` 处理，避免自动重发。

- 邮件草稿：`GET/POST /mail/drafts`、`PATCH /mail/drafts/{draftID}`、`POST /mail/drafts/{draftID}/attachments`、`POST /mail/drafts/{draftID}/send`、`POST /mail/drafts/{draftID}/resolve-sent`。真正发信必须传 `confirmed: true`。草稿状态可能为 `draft`、`sending`、`sent` 或 `sent_unknown`；`sent_unknown` 不应自动重发。
- 导出：`POST /exports` 返回 `202`，用返回的 `id` 调用 `GET /exports/{exportID}` 轮询并从 `/exports/{exportID}/content` 下载；下载响应不缓存。
- 管理员备份恢复：`POST /api/v1/admin/backups` 和 `POST /api/v1/admin/restores` 返回异步任务。查询 `GET /admin/backups/{backupID}` 时通过 `artifactsReady` 判断产物是否就绪，服务端不返回内部文件路径。恢复详情的 `mode` 为 `isolated_validation`；审批在状态不匹配时返回 `409`，待审批且确认后返回 `501 PRODUCTION_RESTORE_DISABLED`。备份产物使用 AES-256-GCM 分块加密；恢复仅做隔离可读性、归档路径和校验验证，不切换当前数据库。
- 管理员备份和恢复接口在客户端只显示给 `role=admin` 的账号；普通律师不要尝试调用这些路径。

### 财务与账单

- `GET /finance/summary` 可传 `from`、`to`（YYYY-MM-DD），默认从 UTC 当前日期往前一个月到今天，起始日期晚于结束日期返回 `400 INVALID_DATE_RANGE`。
- 财务流水：`GET/POST /financial-entries`、`PATCH /financial-entries/{entryID}`；金额和账单数量使用字符串，不要使用 Dart `double`。
- 账单：`GET/POST /bills`、`GET/PATCH /bills/{billID}`。创建时必须提供非空 `billNumber`。
- 条目：`GET/POST /bills/{billID}/items`、`PATCH/DELETE /bills/{billID}/items/{itemID}`；服务端按数量和单价重算条目金额。
- 付款：`GET/POST /bills/{billID}/payments`、`DELETE /bills/{billID}/payments/{paymentID}`；付款超过未收余额会返回 `PAYMENT_EXCEEDS_BALANCE`。

账单详情响应节选（条目、付款分别通过上述列表接口查询）：

```json
{
  "id": "bill-uuid",
  "billNumber": "B-2026-001",
  "status": "issued",
  "currency": "CNY",
  "totalAmount": "2000.00",
  "paidAmount": "1000.00",
  "outstandingAmount": "1000.00"
}
```

### 密钥管理

- 管理员通过 `GET /api/v1/admin/security/key` 查看密钥管理器模式和当前版本，不会返回任何密钥材料。
- `POST /api/v1/admin/security/key/rotate` 需要 `confirmed: true`；本地 AES-GCM 模式会返回受控错误，Vault Transit 模式才执行轮换。
- 更新 DeepSeek 配置时传 `clearApiKey: true` 可撤销已保存的 API Key；它不能和 `apiKey` 同时使用。

## 异步任务和取消

AI 运行、OCR、转写、导出、备份和恢复提交后返回 `202`，其中 `jobId` 用于 `GET /jobs/{jobID}`，业务详情需要 `runId`（AI 运行）或 `id`（其他资源）；客户端按退避策略轮询状态，处理 `queued`、`running`、`completed`、`failed`。AI 运行可调用 `POST /ai/runs/{runID}/cancel`。网络超时后不要自动创建第二个运行，优先查询原 ID。

通用轮询建议：0.5 秒、1 秒、2 秒、4 秒，最大间隔 5 秒；达到客户端总超时后保留资源 ID，允许用户手动刷新。

## Flutter model 字段约定

- UUID：字符串，使用 `UuidValue` 或普通 `String`。
- 时间点：RFC 3339 字符串，解析为 UTC `DateTime`。
- 日期：`YYYY-MM-DD` 字符串，不要按时间点解析后再本地化。
- 金额/数量：字符串，例如 `"1000.00"`；服务端会拒绝超过两位小数的金额。
- 可选 UUID、日期和时间：响应可能是 `null`，model 需要使用 nullable 字段。
- `scanStatus`：`pending`、`passed`、`failed`；只有 `passed` 才显示预览、下载、OCR 或外发按钮。
- 任务状态通常为 `queued`、`running`、`completed`、`failed`；备份/恢复还可能返回 `succeeded`、`validating`。

## Agent SSE 客户端注意事项

- SSE 响应是 `text/event-stream`，每条事件包含 `id`、`event` 和 `data`。
- 保存最后一个整数 `id`，断线重连时设置 `Last-Event-ID`。
- `message.delta` 和 `reasoning.delta` 的 `data` 是 JSON；不要依赖事件到达顺序之外的字段。
- 收到 `run.completed` 后关闭连接；若流提前结束，使用 `GET /ai/runs/{runID}` 做最终状态确认。
- 协作被撤销后，服务端会返回资源不可见或结束事件；客户端应清理案件上下文和当前 AI 输出。

## OpenAPI

- 可浏览文档：`GET /docs`。
- 规范文件：`GET /openapi.yaml`。
- 可使用 OpenAPI Generator 的 Dart Dio 生成客户端：

```bash
openapi-generator-cli generate \
  -i http://localhost:9852/openapi.yaml \
  -g dart-dio \
  -o ./generated/juriona_api
```

SSE、multipart 文件和安全存储 token 通常需要在生成客户端外增加 Flutter 适配层。
