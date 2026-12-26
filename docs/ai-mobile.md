# 移动端 AI 接口

接口路径省略 `/api/v1`，统一使用 Juriona `Authorization: Bearer <accessToken>`。上传、普通对话和 Agent 复用当前账号的 DeepSeek 配置。部署时先应用 `00016_ai_chat_extensions.sql` 和 `00017_ai_session_pins.sql`，再更新 API 和 Worker。

## 临时附件

拍照、相册或文件选择完成后，先在本地显示预览。用户确认向账号所配置的 DeepSeek 服务外发后，调用 `POST /ai/attachments`：

```text
Content-Type: multipart/form-data
confirmed: true
file: <单个文件>
```

成功返回 `201`：

```json
{
  "id": "b3f8aec0-d223-49b3-a35c-a7ccd91b14d8",
  "filename": "合同.pdf",
  "byteSize": 4096,
  "expiresAt": "2026-12-26T11:00:00Z"
}
```

- 将响应中的 `id` 放入普通对话或 Agent 运行的 `attachmentIds`。不要把文件内容、供应商文件编号或本地文件路径放进消息正文。文件需使用 `deepseek-flash`。同一条消息最多 10 个不同附件，合计不超过 24 MiB，单文件不超过 8 MiB。
- 支持 JPEG、PNG、GIF、WebP、PDF、DOCX、PPTX、XLSX、UTF-8 TXT/MD/CSV/JSON。iOS 选到 HEIC/HEIF 时，客户端应先转换为 JPEG 或 PNG。服务端检查大小和类型，文件解析由 DeepSeek 完成。
- 仅当前上传账号可引用文件，切换服务地址后需重新上传。附件只作用于本次发送，不加入案件材料，也不会在后续问答中自动重新发送。普通对话历史保存文件名称和上传元数据；原始文件及供应商编号不随历史返回。
- 用户移除已经上传的附件时，可调用 `DELETE /ai/attachments/{attachmentID}`。`204` 表示 Juriona 引用已失效；DeepSeek 文件按上传时设置的 1 小时有效期清理。Worker 定期清理过期引用。
- 主要错误：`400 EXTERNAL_CONFIRMATION_REQUIRED`、`409 CHAT_PROFILE_REQUIRED`、`413 AI_ATTACHMENT_TOO_LARGE`、`415 AI_ATTACHMENT_UNSUPPORTED`、`502 AI_ATTACHMENT_UPLOAD_FAILED`。发送时 `422 AI_ATTACHMENT_UNAVAILABLE` 表示文件不属于当前账号、已过期或被移除、服务地址不符、重复或合计超限；`422 AI_ATTACHMENT_MODEL_REQUIRED` 表示需要切换至 `deepseek-flash`。Agent 等待队列期间也会重新检查附件。

## 普通对话：深度思考与智能搜索

`POST /ai/chats/{chatID}/messages`：

```json
{
  "message": "请介绍逾期付款纠纷中的相关规则。",
  "stream": true,
  "thinking": "high",
  "webSearch": true,
  "publicSearchConfirmed": true,
  "attachmentIds": ["b3f8aec0-d223-49b3-a35c-a7ccd91b14d8"]
}
```

- 开启「深度思考」可用 `thinking: high`；关闭用 `none`。其他支持值为 `low`、`max`。省略时使用账号默认值。
- 用户开启「智能搜索」后，发送消息时同时传 `webSearch: true` 与 `publicSearchConfirmed: true`。Juriona 在 `/chat/completions` 中声明 `deepseek_web_search`，模型根据对话自行决定是否联网。无独立检索词表单，也不请求 `/tools/search`。关闭时省略这两个字段。
- 官方 DeepSeek 的 `deepseek-flash` 支持该工具，其他配置返回 `422 CHAT_SEARCH_UNAVAILABLE`。启用后，DeepSeek 可根据收到的对话上下文决定公开检索内容；关闭开关则不提供联网工具。
- 普通回复仍通过 `message.delta` 流式呈现。如果模型联网，先可收到 `search.started`；最终 `search.completed` 携带模型引用及带编号的正文，紧接 `chat.completed`。没有引用时 `sources` 为空。`thinking.started` 只表示思考状态；原始推理和工具调用参数不会转发。失败为 `chat.failed`，断流请查历史，不自动重发。

`search.completed` 示例：

```text
event: search.completed
data: {"answer":"相关规定可见原文。 [1]","sources":[{"number":1,"title":"网页标题","url":"https://example.org/source","snippet":""}]}

```

普通 JSON 响应和历史列表的每轮也含 `sources` 与 `attachments`。正文中的 `[n]` 按来源 `number` 对照，来源 URL 由用户主动点击打开。

## Agent：模型、思考强度和会话

`GET /ai/models` 返回账号默认值及可选模型。直连官方服务时返回 Juriona 支持的 Flash 与 V4 Pro 以及账号配置的模型；使用兼容地址时只返回账号配置的模型。这是服务端允许的选择列表，账号额度和实际模型权限仍由服务商决定。

```json
{
  "defaultModel": "deepseek-v4-pro",
  "thinkingDefault": "high",
  "items": [
    {"id":"deepseek-v4-pro","attachments":false},
    {"id":"deepseek-flash","attachments":true}
  ]
}
```

`POST /ai/sessions/{sessionID}/runs` 可传 `model`、`thinking`、`attachmentIds`。客户端应保存当前会话的选项，并在每次发送时传入；省略时用账号默认值。它们不会修改 `/me/ai-profile`。`202` 回传生效的 `model`、`thinking` 及 `runId`。单个会话同一时间只允许一个排队或执行中的任务。

Agent 的 `externalScope` 默认用 `none`。选择已通过扫描并授权外发的案件材料时，沿用 `approved_documents`、`documentsConfirmed: true` 和 `documentIds`。这与临时 `attachmentIds` 是两类编号，可同时提交；临时附件不能与 `public_search` 或 CLI Agent 同用。Agent 页面不需要公开搜索开关。

| 接口 | 用法 |
|---|---|
| `GET /ai/sessions/{sessionID}/messages?offset=0&limit=20` | 取得按创建时间升序排列的已完成轮次。返回 `items` 和 `hasMore`；每项含 `runId`、`question`、`answer`、`model`、`createdAt`。按已收到条数增加 offset 继续分页。 |
| `PATCH /ai/sessions/{sessionID}` | 传 `{"title":"新名称"}` 重命名，或 `{"pinned":true}` 置顶、`{"pinned":false}` 取消置顶。成功返回 `id`、`title`、`updatedAt` 和 `pinnedAt`。 |
| `DELETE /ai/sessions/{sessionID}` | `204` 表示删除会话、问答、运行事件、任务记录及本地运行上下文。`409 AI_SESSION_BUSY` 时先结束或取消任务。案件、单独保存的提案和账号级记忆不随会话删除。 |

通过 `GET /ai/runs/{runID}/events` 接收 SSE，并用 `Last-Event-ID` 续传。`reasoning.delta` 只报告思考状态；`agent.event` 的 `choices[0].message.tool_calls` 仅含调用 ID 和工具名，工具返回用 `role: tool` 和 `tool_id` 表示。`message.delta.text` 是正文增量，`run.completed.content` 为最终正文。界面可默认折叠思考和工具摘要，展开后不应显示内部推理、工具原始参数或结果。

普通对话的 `PATCH /ai/chats/{chatID}` 也接受 `pinned`。两类会话列表都先按置顶时间倒序，再按更新时间倒序；取消置顶后恢复原有排序。批量删除由客户端逐个调用原有 `DELETE`，失败条目保留以供重试。
