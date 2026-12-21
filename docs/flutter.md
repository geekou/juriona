# Flutter 对接指南

## 地址与认证

- API 根路径：`http://localhost:9852/api/v1`（生产环境替换为实际域名；OpenAPI 的相对 server 也支持反向代理部署）。
- 登录：`POST /auth/login`，返回不透明 `accessToken`、`refreshToken` 和过期时间。
- access token 建议保存到 `flutter_secure_storage`；refresh token 只保存到系统安全存储。
- access token 失效时只允许一个请求执行 `POST /auth/refresh`，其余请求等待轮换结果。刷新失败时清除本地会话并回到登录页。
- 退出：`POST /auth/logout`。账号停用、refresh token 重放或管理员撤销会话后，服务端返回 `401`。
- 需要认证的请求使用 `Authorization: Bearer <accessToken>`；不要把 token 放到 URL、日志或错误上报内容中。
- 建议所有请求携带客户端生成的 `X-Request-ID`，服务端会在响应中原样返回或生成该字段。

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
- 带 `ETag`/`If-Match` 的更新发生 `412` 时，重新拉取资源并提示用户处理冲突。
- 网络超时后的写操作先查询原资源状态；当前 API 不会把 `Idempotency-Key` 作为业务幂等保证，客户端不要因为超时直接重复创建。

## 资源接口速查

所有路径都相对于 `/api/v1`，除管理员路径外都需要 Bearer access token。

| 模块 | 接口 |
| --- | --- |
| 认证 | `POST /auth/login`、`POST /auth/refresh`、`POST /auth/register`、`POST /auth/logout`、`GET/PATCH /me` |
| 工作台 | `GET /dashboard`、`GET /search?q=...` |
| 案件 | `GET/POST /cases`、`GET/PATCH /cases/{caseID}`、`POST /cases/{caseID}/close`、`GET /cases/{caseID}/print` |
| 协作 | `GET/POST /cases/{caseID}/collaborators`、`DELETE /cases/{caseID}/collaborators/{userID}` |
| 事项/当事人 | `GET/POST/PATCH /cases/{caseID}/matters`、`GET/POST/PATCH /cases/{caseID}/parties` |
| 客户 | `GET/POST /clients`、`GET/PATCH /clients/{clientID}` |
| 规划 | `GET/POST /calendar-events`、`PATCH /calendar-events/{eventID}`；`GET/POST /tasks`、`PATCH /tasks/{taskID}` |
| 文档 | `GET/POST /cases/{caseID}/documents`、`GET/PATCH /documents/{documentID}`、`POST /documents/{documentID}/versions`、`GET /documents/{documentID}/content` |
| AI | `GET/POST /ai/sessions`、`POST /ai/sessions/{sessionID}/runs`、`GET /ai/runs/{runID}`、`GET /ai/runs/{runID}/events`、`POST /ai/runs/{runID}/cancel`；支持 `coordinator`、`chain`、`parallel`、`cycle`、`team`、`swarm`、`graph`、`workflow`、`a2a`、`codex`、`claude_code` |
| AI 配置 | `GET/PUT /me/ai-profile`、`GET/POST/DELETE /me/ai-memories`、`GET/PUT/DELETE /me/mcp-configs`、`GET/PUT/DELETE /me/skill-configs` |
| AI 文档 | `POST /ai/documents/{documentID}/external-file`、`POST /ai/documents/{documentID}/ocr`、`GET /ai/document-jobs/{jobID}`、`GET/DELETE /ai/external-files` |
| 法规 | `GET /laws`、`GET /laws/{lawID}`、`GET/POST /cases/{caseID}/law-links`、`GET /news`、`GET /templates`、`GET /templates/{templateID}` |
| 财务 | `GET/POST /financial-entries`、`PATCH /financial-entries/{entryID}`、`GET /finance/summary` |
| 账单 | `GET/POST /bills`、`GET/PATCH /bills/{billID}`、`GET/POST/PATCH/DELETE /bills/{billID}/items`、`GET/POST/DELETE /bills/{billID}/payments` |
| 计算器 | `POST /calculators/{kind}/calculate`，kind 为 `litigation_fee`、`preservation_fee` 或 `delay_interest` |
| 邮件 | `GET/PUT/DELETE /me/mail-profile`、`GET /mail/messages`、`GET /mail/messages/{sequence}`、`POST /mail/messages/send` |
| 邮件草稿 | `GET/POST /mail/drafts`、`PATCH /mail/drafts/{draftID}`、`POST /mail/drafts/{draftID}/attachments`、`POST /mail/drafts/{draftID}/send`、`POST /mail/drafts/{draftID}/resolve-sent` |
| 作业 | `GET/POST /exports`、`GET /exports/{exportID}`、`GET /exports/{exportID}/content`、`GET/POST/PATCH /transcriptions`、`GET /jobs/{jobID}` |
| AI 提案 | `GET/POST /ai/write-proposals`、`POST /ai/write-proposals/{proposalID}/confirm` |
| 管理员 | `/admin/invitations`、`/admin/users`、`/admin/audit-events`、`/admin/backups`、`/admin/restores`、`/admin/security/key` |

完整字段、状态码和请求体以 `GET /openapi.yaml` 为准；可直接导入 Swagger UI、Postman 或 OpenAPI Generator。

## 文件上传与下载

案件文档使用 `multipart/form-data`：字段包括 `file`、`title`、`visibility` 和 `downloadAllowed`。

- 上传返回文档 ID、版本 ID、大小和 SHA-256。
- 下载必须请求 `/documents/{documentID}/content`，不要把 URL 长期缓存。
- 服务端每次检查当前案件授权；响应 `Cache-Control: no-store`。
- 文件扫描未通过前，客户端不应提供预览或下载入口。

## AI SSE

1. `POST /ai/sessions/{sessionID}/runs` 创建运行，拿到 `runId`。
2. `GET /ai/runs/{runID}/events` 使用 `text/event-stream` 连接。
3. 事件名包括：`run.started`、`reasoning.delta`、`message.delta`、`tool.event`、`tool.calls`、`citation`、`run.completed`、`run.failed`。
4. 事件有递增 `id`；断线重连时带 `Last-Event-ID`。重连前服务端重新鉴权，撤销协作后不能继续得到该案件的事件。
5. `reasoning.delta` 是分析过程事件，不要默认展示为最终法律意见。只展示最终 `message.delta` 聚合结果，并标记“AI 生成，待律师复核”。
6. `public_search` 必须显式传 `publicSearchConfirmed: true`；案件材料不会因启用搜索自动发送。
7. 连接建立后遇到错误使用 `run.failed`，不要只依赖 HTTP 状态码。运行状态也可通过 `GET /ai/runs/{runID}` 查询。

### 文档外发、OCR 与转写

- `POST /ai/documents/{documentID}/external-file` 上传并解析文档；请求必须显式传 `confirmed: true` 和 `purpose`（`text_recognition`、`rich_layout_recognition` 或 `user_data`）。
- `POST /ai/documents/{documentID}/ocr` 创建 OCR 异步任务，同样要求 `confirmed: true`；使用 `GET /ai/document-jobs/{jobID}` 查询状态和结果。
- `GET /ai/external-files` 列出当前账号的 DeepSeek 文件；`DELETE /ai/external-files/{fileID}` 立即撤销远端文件并标记本地记录删除。文件默认 30 天后清理。
- `externalScope: approved_documents` 只有在 `documentsConfirmed: true`、案件授权仍有效、文档扫描通过且已存在外发文件记录时才可使用。撤销案件协作后，新的 AI 请求和运行中的事件流都会停止访问案件材料。
- `POST /transcriptions` 是 DeepSeek ASR 任务，使用 `multipart/form-data` 的 `file` 和 `confirmed=true` 字段；仅接受 WAV/Ogg Opus，最大 8 MiB。使用 `GET /transcriptions/{transcriptionID}` 查询 `queued`、`running`、`completed` 或 `failed`。
- `POST /transcriptions/{transcriptionID}/save` 可保存到案件办理事项、日程或两者；同时传 `caseId` 和 `eventId` 时，二者必须属于同一案件。

### 邮件草稿与异步任务

- 邮件草稿：`GET/POST /mail/drafts`、`PATCH /mail/drafts/{draftID}`、`POST /mail/drafts/{draftID}/attachments`、`POST /mail/drafts/{draftID}/send`、`POST /mail/drafts/{draftID}/resolve-sent`。真正发信必须传 `confirmed: true`。草稿状态可能为 `draft`、`sending`、`sent` 或 `sent_unknown`；`sent_unknown` 不应自动重发。
- 导出：`POST /exports` 返回 `202`，使用 `GET /exports/{exportID}` 轮询并从 `/exports/{exportID}/content` 下载；下载响应不缓存。
- 管理员备份恢复：`POST /api/v1/admin/backups` 和 `POST /api/v1/admin/restores` 返回异步任务。备份产物使用 AES-256-GCM 分块加密；恢复仅做隔离可读性、归档路径和校验验证，不切换当前数据库。
- 管理员备份和恢复接口在客户端只显示给 `role=admin` 的账号；普通律师不要尝试调用这些路径。

### 财务与账单

- 财务流水：`GET/POST /financial-entries`、`PATCH /financial-entries/{entryID}`；金额和账单数量使用字符串，不要使用 Dart `double`。
- 账单：`GET/POST /bills`、`GET/PATCH /bills/{billID}`。
- 条目：`GET/POST /bills/{billID}/items`、`PATCH/DELETE /bills/{billID}/items/{itemID}`；服务端按数量和单价重算条目金额。
- 付款：`GET/POST /bills/{billID}/payments`、`DELETE /bills/{billID}/payments/{paymentID}`；付款超过未收余额会返回 `PAYMENT_EXCEEDS_BALANCE`。

账单详情响应示例：

```json
{
  "id": "bill-uuid",
  "billNumber": "B-2026-001",
  "status": "issued",
  "currency": "CNY",
  "totalAmount": "2000.00",
  "paidAmount": "1000.00",
  "outstandingAmount": "1000.00",
  "items": [],
  "payments": []
}
```

### 密钥管理

- 管理员通过 `GET /api/v1/admin/security/key` 查看密钥管理器模式和当前版本，不会返回任何密钥材料。
- `POST /api/v1/admin/security/key/rotate` 需要 `confirmed: true`；本地 AES-GCM 模式会返回受控错误，Vault Transit 模式才执行轮换。
- 更新 DeepSeek 配置时传 `clearApiKey: true` 可撤销已保存的 API Key；它不能和 `apiKey` 同时使用。

## 异步任务和取消

异步接口返回 `202` 和资源 ID；客户端按退避策略轮询状态，处理 `queued`、`running`、`completed`、`failed`。AI 运行可调用 `POST /ai/runs/{runID}/cancel`。网络超时后不要自动创建第二个运行，优先查询原 ID。

通用轮询建议：0.5 秒、1 秒、2 秒、4 秒，最大间隔 5 秒；达到客户端总超时后保留资源 ID，允许用户手动刷新。

## Flutter model 字段约定

- UUID：字符串，使用 `UuidValue` 或普通 `String`。
- 时间点：RFC 3339 字符串，解析为 UTC `DateTime`。
- 日期：`YYYY-MM-DD` 字符串，不要按时间点解析后再本地化。
- 金额/数量：字符串，例如 `"1000.00"`；服务端会拒绝超过两位小数的金额。
- 可选 UUID、日期和时间：响应可能是 `null`，model 需要使用 nullable 字段。
- `scanStatus`：`pending`、`passed`、`failed`；只有 `passed` 才显示预览、下载、OCR 或外发按钮。
- 任务状态通常为 `queued`、`running`、`completed`、`failed`；备份/恢复还可能返回 `succeeded`、`validating`。

## SSE 客户端注意事项

- SSE 响应是 `text/event-stream`，每条事件包含 `id`、`event` 和 `data`。
- 保存最后一个整数 `id`，断线重连时设置 `Last-Event-ID`。
- `message.delta` 和 `reasoning.delta` 的 `data` 是 JSON；不要依赖事件到达顺序之外的字段。
- 收到 `run.completed` 或 `run.failed` 后关闭连接；同时使用 `GET /ai/runs/{runID}` 做最终状态确认。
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
