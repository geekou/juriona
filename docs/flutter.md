# Flutter 对接指南

## 开发环境启动

仓库根目录提供 `.env.example`。本机运行时，复制为 `.env`，在文件中设置 `JURIONA_DATABASE_URL` 和稳定的 `JURIONA_ENCRYPTION_KEY`；加密密钥变更会导致此前保存的邮箱、AI 等凭据无法解密。启动前将配置导入各终端环境（Bash：`set -a; . ./.env; set +a`）。

Docker Compose 默认会在 `juriona-secrets` 卷中生成并复用数据库密码和本地加密密钥，`.env` 中的本机数据库 URL 不会用于容器间连接。

## 地址与认证

- API 根路径：`http://localhost:9852/api/v1`（生产环境替换为实际域名；OpenAPI 的相对 server 也支持反向代理部署）。
- 登录使用 `POST /auth/login`，例如 `{"identifier":"陈律师","password":"示例登录密码仅供演示"}`。登录框可输入邮箱、手机号或用户名。也可以单独传 `email`、`phone` 或 `username` 代替 `identifier`，一次只传一种。成功返回 `accessToken`、`refreshToken`、过期时间和 `user`。
- 账号统一为 `role: "lawyer"`。登录、注册、刷新和 `/me` 响应中的 `isAdmin` 表示是否具备系统管理权限；客户端用 `isAdmin == true` 显示管理入口。旧版本客户端若仍检查 `role == "admin"`，升级后需要改用这一字段。
- access token 建议保存到 `flutter_secure_storage`；refresh token 只保存到系统安全存储。
- access token 失效时只允许一个请求执行 `POST /auth/refresh`，其余请求等待轮换结果。刷新失败时清除本地会话并回到登录页。
- 退出：`POST /auth/logout`。账号停用、refresh token 重放或管理员撤销会话后，服务端返回 `401`。
- 需要认证的请求使用 `Authorization: Bearer <accessToken>`；不要把 token 放到 URL、日志或错误上报内容中。
- 建议所有请求携带客户端生成的 `X-Request-ID`，值应为 1–128 字节且不含 ASCII 控制字符。缺失或无效时服务端生成 UUID，以响应头为准。

## 邀请与注册

1. 管理员调用 `POST /admin/invitations`，请求体留空或发送 `{}`。响应为 `201`，包含 `id`、`token` 和 `expiresAt`。只在创建成功时展示一次邀请码 `token`，可复制后私下交给受邀人。
2. 注册页必须填写邮箱。先调用 `POST /auth/email-verifications` 发送 `{"invitationToken":"管理员提供的码","email":"lawyer@example.org"}`。Spug 接受发送后返回 `202`、`expiresAt`、`resendAfter` 和 `requestId`；把邮件中的 6 位码填入注册表单。验证码 10 分钟有效，每个邮箱或邀请码 60 秒只能申请一次。重复邮箱返回 `409 EMAIL_ALREADY_EXISTS`，发送太频繁返回 `429 VERIFICATION_RATE_LIMITED`；`503 EMAIL_VERIFICATION_UNAVAILABLE` 表示服务端未配置 Spug 模板编码，`502 EMAIL_VERIFICATION_SEND_FAILED` 表示 Spug 未接受发送请求。Spug 的 `202` 只表示已受理，不保证最终送达。
3. 注册页调用 `POST /auth/register`，提交 `invitationToken`、`email`、`emailVerificationCode`、`displayName` 和至少 10 个字符的 `password`；`phone` 和 `username` 可选。例：

   ```json
   {"invitationToken":"管理员提供的码","displayName":"陈律师","email":"lawyer@example.org","emailVerificationCode":"153146","phone":"13800138000","password":"示例登录密码仅供演示"}
   ```

4. 成功返回 `201` 和登录令牌。邀请码过期或已用返回 `400 INVITATION_INVALID`；错误、过期或用完尝试次数返回 `400 EMAIL_VERIFICATION_INVALID`。升级前签发的限邮箱邀请码仍需填写原邮箱，否则返回 `400 INVITATION_EMAIL_MISMATCH`。注册失败不会消耗邀请码或正确验证码。
5. 手机号支持中国大陆 11 位号码和带 `+` 的国际号码。大陆号码统一返回 `+86` 前缀，其他地区使用 `+` 加 7–15 位数字。用户名为 2–32 个字符，可用中文、字母、数字、组合标记、下划线和短横线，至少含一个汉字或其他字母。邮箱和用户名忽略大小写判重。手机号当前只做格式校验，可作为邮箱验证账号的附加登录标识；仅手机号注册暂不开放。
6. 登录不需要验证码，仍通过 `identifier`（邮箱、手机号或用户名之一）和密码登录。账号响应中的 `email`、`phone` 和 `username` 是可选字段；管理员用户列表也提供这三个字段。重复账号返回 `409 EMAIL_ALREADY_EXISTS`、`PHONE_ALREADY_EXISTS` 或 `USERNAME_ALREADY_EXISTS`。

### 找回密码

1. 忘记密码页面调用 `POST /auth/password-resets`：`{"email":"lawyer@example.org"}`。无论邮箱是否注册、是否在发送冷却期内或 Spug 是否受理，服务端都返回相同的 `202 {"status":"accepted"}`，避免泄露账号信息；已注册且不在冷却期的邮箱会收到 Spug 邮件验证码。
2. 用户输入 6 位验证码和新密码后调用 `POST /auth/password-resets/confirm`：`{"email":"lawyer@example.org","emailVerificationCode":"153146","newPassword":"新的十位以上密码"}`。验证码 10 分钟有效，每个邮箱 60 秒只能申请一次，错误最多 5 次，成功后立即失效。
3. 重置成功返回 `200 {"status":"password_reset"}`，所有设备的登录会话立即失效；客户端清除本地令牌并回到登录页。登录仍只需要账号标识和新密码。

验证码发送服务端配置：在 Spug 控制台选择官方邮件验证码模板，把 `/mail/<TEMPLATE_CODE>` 中的模板编码配置为 `JURIONA_SPUG_MAIL_TEMPLATE_CODE`。Compose 部署在 `.env` 中配置；本机部署在 API 进程环境中配置。模板编码是服务端凭据，不要发给 Flutter 客户端。注册验证码表在迁移 `00026_signup_email_verifications.sql` 中创建，密码找回验证码表在 `00027_password_reset_email_verifications.sql` 中创建。

## 个人设置

以下路径相对于 `/api/v1`，都需要当前账号的 Bearer token。通过 HTTPS 提交凭据，关闭请求体日志。

- 昵称：`PATCH /me` 提交 `{"displayName":"新昵称"}`。登录、注册、刷新令牌响应中的 `user` 和 `GET/PATCH /me` 返回的用户对象均包含 `hasAvatar`。
- 更换登录邮箱：`PUT /me/email` 提交 `{"email":"new@example.org","currentPassword":"当前密码"}`。请让用户核对新地址，最长 254 字节。当前仅验证密码与邮箱格式，未验证新邮箱的收件权。`400 EMAIL_UNCHANGED` 表示地址未变，`400 INVALID_MAIL_ADDRESS` 表示格式错误，`409 EMAIL_ALREADY_EXISTS` 表示地址已占用。此操作不改变 `/me/mail-profile` 的收发信邮箱。
- 新增或更换手机号用 `PUT /me/phone`，提交 `{"phone":"13900139000","currentPassword":"当前密码"}`。格式不符返回 `400 INVALID_PHONE`，号码未变返回 `400 PHONE_UNCHANGED`。
- 新增或修改用户名用 `PUT /me/username`，提交 `{"username":"chen_law","currentPassword":"当前密码"}`。格式不符返回 `400 INVALID_USERNAME`，未变返回 `400 USERNAME_UNCHANGED`。用户名用于登录，昵称用于展示。
- 修改密码：`PUT /me/password` 提交 `{"currentPassword":"当前密码","newPassword":"用户输入的新密码"}`。新密码至少 10 个字符，不能全为空白或与旧密码相同，否则返回 `400 INVALID_PASSWORD`。
- 修改邮箱、手机号、用户名或密码返回 `403 INVALID_CURRENT_PASSWORD` 时提示重新输入当前密码。成功均返回 `204`（空响应体），所有设备的 access token 和 refresh token 立即失效。清除本地令牌并返回登录页，使用更新后的凭据重新登录。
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
- 金额使用十进制字符串，避免使用 Dart `double` 做金额计算。
- 网络超时后的写操作先查询原资源状态；当前 API 不会把 `Idempotency-Key` 作为业务幂等保证，客户端不要因为超时直接重复创建。

## 资源接口速查

下表相对于 `/api/v1`。登录、刷新、邮箱验证码和邀请注册允许匿名访问；其余接口都需要 Bearer token。`/admin/*`、`/backups` 和 `/restores` 还要求管理员角色。站点根路径下的 `GET /healthz`、`GET /docs`、`GET /docs/` 和 `GET /openapi.yaml` 无需认证。

| 模块 | 接口 |
| --- | --- |
| 认证与账号 | `POST /auth/login`、`POST /auth/refresh`、`POST /auth/register`、`POST /auth/logout`、`GET/PATCH /me` |
| 个人设置 | `PUT /me/email`、`PUT /me/phone`、`PUT /me/username`、`PUT /me/password`、`GET/PUT/DELETE /me/avatar` |
| 工作台 | `GET /dashboard`、`GET /search` |
| 常用导航 | `GET/POST /me/navigation`、`PATCH/DELETE /me/navigation/{linkID}`、`PATCH /me/navigation/{linkID}/preferences`、`PUT /me/navigation/order` |
| 案件 | `GET/POST /cases`、`GET /cases/options`、`GET/PATCH/DELETE /cases/{caseID}`、`POST /cases/{caseID}/close`、`POST /cases/{caseID}/reopen`、`GET /cases/{caseID}/print` |
| 案件数量统计 | `GET /cases/statistics`、`GET /cases/statistics?year=2026` |
| 事项与当事人 | `GET/POST /cases/{caseID}/matters`、`PATCH/DELETE /cases/{caseID}/matters/{matterID}`、`GET/POST /cases/{caseID}/parties`、`PATCH/DELETE /cases/{caseID}/parties/{partyID}` |
| 协作 | `GET/POST /cases/{caseID}/collaborators`、`DELETE /cases/{caseID}/collaborators/{userID}` |
| 客户 | `GET/POST /clients`、`GET/PATCH/DELETE /clients/{clientID}`、`GET /clients/{clientID}/cases` |
| 日程与待办 | `GET/POST /calendar-events`、`PATCH/DELETE /calendar-events/{eventID}`、`GET/POST /tasks`、`PATCH/DELETE /tasks/{taskID}` |
| 文档 | `GET/POST /cases/{caseID}/documents`、`GET/PATCH/DELETE /documents/{documentID}`、`POST /documents/{documentID}/versions`、`GET /documents/{documentID}/content` |
| 案件材料文件夹 | `GET/POST /cases/{caseID}/document-folders`；上传时在 multipart 表单传可选的 `folderId`，材料列表返回该字段 |
| 纯聊天 | `GET/POST /ai/chats`、`PATCH/DELETE /ai/chats/{chatID}`、`GET/POST /ai/chats/{chatID}/messages` |
| Agent 会话与运行 | `GET/POST /ai/sessions`、`POST /ai/sessions/{sessionID}/runs`、`GET /ai/runs/{runID}`、`GET /ai/runs/{runID}/events`、`POST /ai/runs/{runID}/cancel` |
| AI 配置与记忆 | `GET/PUT /me/ai-profile`、`GET/POST /me/ai-memories`、`DELETE /me/ai-memories/{memoryID}` |
| 邮箱 | `GET/PUT/DELETE /me/mail-profile`、`GET /mail/messages`、`GET /mail/messages/{sequence}`、`POST /mail/messages/send` |
| 邮件草稿 | `GET/POST /mail/drafts`、`PATCH /mail/drafts/{draftID}`、`POST /mail/drafts/{draftID}/attachments`、`POST /mail/drafts/{draftID}/send`、`POST /mail/drafts/{draftID}/resolve-sent` |
| 财务 | `GET/POST /financial-entries`、`PATCH/DELETE /financial-entries/{entryID}`、`GET /finance/summary` |
| 法规 | `GET /laws`、`GET /laws/{lawID}`、`POST /laws/{lawID}/download`、`GET /laws/{lawID}/content`、`GET/POST /cases/{caseID}/law-links`；管理员：`POST /admin/laws/sync`、`POST /admin/laws/sync/batch`、`GET /admin/laws/sync/status` |
| 资讯与模板 | `GET /news`；用户：`GET/POST /templates`、`GET/PATCH/DELETE /templates/{templateID}`、`POST /cases/{caseID}/templates/{templateID}/save`；管理员：`GET/POST /admin/templates`、`PATCH/DELETE /admin/templates/{templateID}` |
| 计算器 | `POST /calculators/{kind}/calculate` |
| 作业与导出 | `GET/POST /exports`、`GET /exports/{exportID}`、`GET /exports/{exportID}/content`、`GET /jobs/{jobID}` |
| 转写 | `GET/POST /transcriptions`、`GET/PATCH /transcriptions/{transcriptionID}`、`POST /transcriptions/{transcriptionID}/save` |
| AI 提案 | `GET/POST /ai/write-proposals`、`POST /ai/write-proposals/{proposalID}/confirm` |
| MCP 与 Skills | `GET /me/mcp-configs`、`PUT/DELETE /me/mcp-configs/{name}`、`GET /me/skill-configs`、`PUT/DELETE /me/skill-configs/{name}` |
| AI 文档 | `POST /ai/documents/{documentID}/external-file`、`GET /ai/external-files`、`DELETE /ai/external-files/{fileID}`；`GET /ai/document-jobs/{jobID}` 可查询既有任务 |
| 管理员：备份与恢复 | `GET /backups`、`GET /restores`、`POST /admin/backups`、`GET /admin/backups/{backupID}`、`POST /admin/restores`、`GET /admin/restores/{restoreID}`、`POST /admin/restores/{restoreID}/approve` |
| 管理员：用户 | `POST /admin/invitations`、`GET /admin/users`、`PATCH /admin/users/{userID}/status`、`GET /admin/audit-events` |
| 管理员：密钥 | `GET /admin/security/key`、`POST /admin/security/key/rotate` |

- `GET /search`、`GET /laws`、`GET /templates` 支持 `q`；`GET /cases` 支持 `q` 和 `status`。`GET /news` 可按 `date`（YYYY-MM-DD）筛选。
- 模板正文支持 DOCX 富文本结构：`document.fontFamily`、`fontSize`、`lineSpacing`、`lineNumbers` 和 `paragraphs[].runs[]` 可指定字体、字号、行距、连续行号、段落对齐及段前/段后间距；文本片段可单独设置字体、字号和 `bold`。旧的纯文本 `content` 仍兼容并用默认格式转成 DOCX。管理员在 `/admin/templates` 管理全员预设模板；用户在 `/templates` 创建、编辑和删除自己的私有模板。两类模板都能查看和使用；编辑保存为新的正文版本。有权访问案件的用户把编辑后的 `document` 或 `content` 和 `title` 提交到 `POST /cases/{caseID}/templates/{templateID}/save`，后端生成 `.docx` 案件文档并排队扫描；成功返回 `201` 和 `scanJobId`。

富文书模板示例：

```json
{
  "name": "起诉状模板",
  "document": {
    "fontFamily": "宋体",
    "fontSize": 12,
    "lineSpacing": 150,
    "lineNumbers": true,
    "paragraphs": [
      {"alignment":"center","spacingAfter":12,"runs":[{"text":"民事起诉状","fontFamily":"黑体","fontSize":18,"bold":true}]},
      {"spacingAfter":6,"runs":[{"text":"原告：张三"},{"text":"\n被告：李四"}]}
    ]
  }
}
```

段前/段后间距范围为 0–72 磅，字号为 8–72 磅，行距为 50%–300%。`lineNumbers` 使用 Word 节设置的连续行号。
- 更新案件、客户时可只提交变化的字段，例如 `PATCH /cases/{caseID}` 发送 `{"stage":"intake"}`。省略字段保留原值；案件标题和客户名称不能改成空白。填写账号或客户邮箱时使用单个邮箱地址。
- 删除资源成功统一返回 `204`。案件仅所有者可删除；客户和流水仅本人可删；当事人和办理事项仅案件所有者可删；文档由上传者或案件所有者删除；协作日程和待办可由有权访问案件的成员删除。案件、客户、文档和流水使用软删除，列表、详情、汇总和新生成的导出不再显示；当事人、办理事项、日程和待办直接删除。重复删除或无权访问返回 `404`。删除后刷新对应列表和工作台。
- 案件所有者调用 `POST /cases/{caseID}/close` 结案，调用 `POST /cases/{caseID}/reopen` 重新办理，两者均无需请求体。重新办理后 `status` 恢复为 `active`，`closedAt` 清空，`stage` 保留原值。列表和详情都返回 `closedAt`。仅在本人拥有且 `status == "closed"` 时展示重新办理按钮。非所有者返回 `404`，状态不符返回 `409 CASE_NOT_CLOSED`，成功后刷新案件和工作台。
- 授权协作者时，`POST /cases/{caseID}/collaborators` 可发送 `{"identifier":"陈律师","canDownloadDocuments":false}`。支持与登录相同的账号字段。协作者列表中的邮箱可为空，不返回手机号。
- 日程使用 `startsAt`、`endsAt` 和 `dueDate`，待办使用 `dueAt`。更新日程时也会结合原有时间校验，结束早于开始返回 `400 INVALID_TIME_RANGE`。
- 计算器 `kind` 为 `litigation_fee`、`preservation_fee` 时提交 `amount`；`delay_interest` 提交 `principal`、`startDate`、`endDate`。

请求字段与常见响应见 `GET /openapi.yaml`；可直接导入 Swagger UI、Postman 或 OpenAPI Generator。

## 新建案件

`POST /cases` 仍只要求 `title`。`GET /cases/options` 返回 `categories`（案件分类）、`proceedingTypes`（审理程序）、`partyRoles`（建议角色）和 `causes`（内置常见案由）。分类、程序和角色选项返回 `{value, label}`；选择后提交 `value`。案由直接提交选中或手写的文本，角色也可手写。

| 表单区块 | 字段 |
| --- | --- |
| 基本信息 | `title`、`cause`、`businessType`、`stage`、`caseNumber`（内部编号）、`courtCaseNumber`（法院案号）、`caseCategory`、`proceedingType`、`privateNotes` |
| 委托信息 | `clientId` 或 `newClient`（二选一）、`engagementDate`、`representationSide`（代理方）、`representationAuthority`（代理权限） |
| 法院信息 | `courtName`、`courtDivision`、`courtAddress`、`judgeName`、`judgePhone`、`clerkName`、`clerkPhone` |
| 时间信息 | `intakeDate`（收案）、`filingDate`（立案）、`hearingAt`（开庭）、`limitationDate`（诉讼时效届满） |
| 案情与对方信息 | `facts`（基本案情）、`claims`（诉讼请求）、`disputeIssues`（争议焦点）、`opposingLawyerName`、`opposingLawFirm`、`opposingLawyerPhone` |
| 当事人 | `parties` 数组，每项需 `name` 和 `partyRole`，可补充 `necessaryData` |

选择已有客户时用 `GET /clients?q=姓名或电话` 搜索本人客户，将 ID 传入 `clientId`。直接新建时传 `newClient`，其字段与 `POST /clients` 一致。若某个当事人就是本次委托客户，在该项传 `useCaseClient: true`；若要关联另一位已有客户，在该项传其 `clientId`。

```json
{
  "title": "张三诉李四民间借贷纠纷案",
  "cause": "民间借贷纠纷",
  "caseNumber": "J-2026-001",
  "caseCategory": "civil",
  "proceedingType": "first_instance",
  "newClient": {"name": "张三", "clientType": "individual"},
  "representationSide": "原告",
  "parties": [
    {"name": "张三", "partyRole": "plaintiff", "useCaseClient": true},
    {"name": "李四", "partyRole": "defendant"}
  ]
}
```

创建成功返回 `id`；有关联客户和当事人时还返回 `clientId` 和 `partyIds`。案件、内联新建的客户及当事人全部保存成功才提交。详情和编辑走 `GET/PATCH /cases/{caseID}`；当事人查询和后续编辑走独立接口。案件详情中的 `clientId` 和 `privateNotes` 仅对所有者返回。案件列表及全局搜索都可按内部编号或法院案号匹配。

日期用 `YYYY-MM-DD`，`hearingAt` 用 RFC 3339，详情以 UTC 返回。案件的开庭时间直接用于首页近期开庭列表。编辑时省略字段保留原值，可传 `null` 清除日期、开庭时间或委托客户关联。

## 案件数量统计

首页或统计页调用 `GET /cases/statistics`。按北京时间的案件创建时间统计当前账号拥有或正在协作的案件，包含已结案、已归档的案件，排除已删除的案件。统计日期取系统创建时间 `createdAt`。

- `yearly`：按年份升序返回有案件的年份及数量，如 `[{"year":2025,"count":3},{"year":2026,"count":12}]`。
- `year` 和 `monthly`：默认是当前年份，也可传 `?year=2026` 切换。`monthly` 总是按 1 至 12 月返回 `{month, count}`，没有案件的月份为 `0`。
- `timezone` 固定为 `Asia/Shanghai`。没有任何可见案件时，`yearly` 为 `[]`，所选年份的所有月份为 `0`。

## 首页近期开庭

`GET /dashboard` 的 `upcomingHearings` 返回从当前时刻起到未来 7 天（168 小时）内，当前账号拥有或正在协作的进行中案件的开庭安排。按开庭时间从近到远排序，无安排时返回 `[]`。

每项包含 `caseId`、`title`、`hearingAt`、`courtName`、`courtCaseNumber` 和 `courtDivision`。前端按返回顺序渲染，将 UTC 时间转为本地显示时间，点击条目用 `caseId` 打开案件详情。修改或清除案件里的 `hearingAt` 后，重新请求工作台即可更新列表，无需额外创建日程记录。

## 客户关联案件

客户详情页使用 `GET /clients/{clientID}/cases` 加载「关联案件」。响应包含 `items` 和 `total`，按案件更新时间倒序，包含已结案案件。每项返回案件 ID（`id`）、名称、案由、状态、阶段、业务类型、内部编号、法院案号、法院名称和更新时间。点击条目可用 `id` 进入案件详情。

- `isEngagementClient: true` 表示该客户是本案的委托客户；`partyRoles` 列出该客户在本案关联的当事人角色，比如 `plaintiff`（原告）。同一案件只返回一次，即使两种关联都存在。
- 只匹配已保存的客户 ID，不按姓名推断。客户没有关联案件时返回 `{"items":[],"total":0}`。只能查询本人的客户档案，结果限于有权访问的案件。

## 常用导航

首页调用 `GET /me/navigation`。按返回顺序显示 `items`。每项包含 `id`、`title`、`kind`、`target`、`isDefault`、`favorite` 和 `hidden`。`isDefault: true` 是管理员发布的全员默认项。`kind: web` 使用完整的 HTTP(S) 地址；`kind: app` 使用站内路由，例如 `/cases`，由客户端匹配自己支持的页面。

| 操作 | 请求 |
| --- | --- |
| 添加个人导航 | `POST /me/navigation`，例如 `{"title":"我的法律工具","kind":"web","target":"https://example.org/"}` |
| 编辑个人导航 | `PATCH /me/navigation/{linkID}`，只提交变化的标题、类型或链接 |
| 删除或移除 | `DELETE /me/navigation/{linkID}`；个人项会删除，全员默认项只对当前账号隐藏 |
| 收藏或取消收藏 | `PATCH /me/navigation/{linkID}/preferences`，传 `{"favorite":true}` 或 `{"favorite":false}` |
| 管理隐藏项 | `GET /me/navigation?includeHidden=true`；恢复时向 `preferences` 传 `{"hidden":false}` |
| 查看收藏 | `GET /me/navigation?favoritesOnly=true`；仍遵循账号的排序与可见性 |
| 保存拖拽顺序 | `PUT /me/navigation/order`，以所需顺序提交 `{"ids":["导航 UUID","导航 UUID"]}`。未列出的项恢复默认顺序，传空数组重置个人排序 |

管理员用 `GET/POST /admin/navigation`、`PATCH/DELETE /admin/navigation/{linkID}` 和 `PUT /admin/navigation/order` 管理默认导航。公共项的内容改动对所有账号生效，同时保留个人收藏、隐藏和排序；管理员删除公共项后，它会从所有账号列表移除。管理员接口不返回个人导航。

所有设置保存在账号下，同一账号在其他设备重新读取即可同步。建议首页进入或恢复时重新请求；同账号在多设备保存了不同的排序时，以最后一次成功保存为准。更新、删除和排序成功返回 `204`，客户端可随后刷新列表。

## 法规目录与原版预览

API 和 Worker 默认启用法规目录同步和原版下载。使用前需应用包括 `00024_legal_article_search.sql` 在内的最新迁移。若已有 `.env` 显式设置 `JURIONA_FLK_ENABLED=false`，它仍会关闭官网请求；改为 `true` 或移除这一项后，重启 API 和 Worker 即可启用。服务启动不会主动同步目录。

有管理权限的账号调用 `POST /admin/laws/sync/batch`（例如 `{"pageSize":100}`）一次提交目录同步。Worker 每页完成后至少间隔 3 秒再请求下一页，只导入目录元数据。可用 `q` 限定搜索词、`maxPages` 限定本次页数；省略时同步该查询的所有页，最多到第 10000 页。`POST /admin/laws/sync` 仍可手动导入单页。

批量接口返回 `jobId`，轮询 `GET /jobs/{jobID}` 查看 `status` 和 `progress`。`pagesSynced` 是已处理页数，`synced` 是已处理条目数，`nextPage` 是下一页。`queued` 也可能表示正在等待下一页的限速间隔。

打开同步页面时先请求 `GET /admin/laws/sync/status`，无需本地保存 `jobId`。`localTotal` 是本地已保存的官网目录版本总数，含历史版本和单页导入；`latestJob` 是最近一次批量任务，未同步过时为 `null`。批次中的 `progress.synced` 包含更新已有版本的条数，`progress.total` 是官网返回的该次查询总数（首个成功页之后才有）。用 `lastSyncedPage` 显示最后成功页；`canResume` 为 `true` 时显示「继续同步」，并按下面的续跑规则提交。任务为 `queued` 或 `running` 时可继续轮询其 `jobId`。

| 场景 | 客户端处理 |
| --- | --- |
| 同步中再次点击 | 收到 `409 FLK_SYNC_IN_PROGRESS` 时，继续轮询返回的 `jobId`；若任务恰好结束而未返回 ID，可重新提交。 |
| 同步失败 | 已写入的页保留。确认可恢复后，将旧任务的 `progress.nextPage` 作为新请求的 `page`，并沿用 `q` 和 `pageSize`。例如 `{"page":7,"pageSize":100}`。直接发起默认同步会从第 1 页重新开始。 |
| 官网目录更新 | 从第 1 页重新同步可补齐前面页面新增的条目。同一官网版本更新本地目录，不重复入库；新版本另存，已下载的原件和旧版本保留。官网未返回的记录不会被自动删除。 |

同步由管理员手动发起；服务不定时刷新目录。官网目录的页码可能在两次同步之间变化，续跑用于节省已经处理的页，无法替代从第 1 页完整刷新。

1. `GET /laws?q=诉讼时效&documentType=法律&limit=20&offset=0` 同时搜索本地法规标题、文号、已入库条号和正文。切换关键词或类别时重置 `offset`。每部法规最多返回 3 个 `matchedArticles`（`articleId`、`articleNumber` 和 `snippet`），无法定位到具体条文的正文命中通过 `bodySnippet` 返回。仅同步目录的法规暂时不能命中正文。
2. 用户点开时请求 `GET /laws/{lawID}`，第一次打开会自动排队下载。优先取 DOCX，缺少时取官网 WPS 版，两者都没有时使用 PDF。Worker 保存原件并尝试自动提取正文和条文；旧缓存再次打开时会尝试补建索引，无需重下。轮询详情即可等待，下载或入库失败后可调用 `POST /laws/{lawID}/download` 重试。
3. `original.status=ready` 后，带 Bearer token 请求 `original.previewUrl`。根据 `original.format`（`docx`、`wps`、`doc` 或 `pdf`）选择客户端阅读器；返回的始终是原始文件，不做预览格式转换。`original.indexStatus=indexed` 表示正文已可搜索；`failed` 时仍可查看已缓存原件或打开 `sourceUrl`。同一法规的官网版本分别索引，案件引用仍指向对应版本。
4. DOCX 可由 Worker 直接读取。二进制 WPS/DOC 需要 `soffice`，PDF 文字层需要 `pdftotext`；Compose 镜像包含这两个程序。本机部署时需另外安装。扫描件和无法提取文字的文件仍可预览，但不会生成正文索引。自动提取的条文应与原件核对。

## 文件上传与下载

案件文档使用 `multipart/form-data`：字段包括 `file`、`title`、`visibility` 和 `downloadAllowed`。

- 首次上传返回 `id`，新增版本返回 `documentId`。两者还返回本次上传时间 `uploadedAt`、`versionId`、`size`、`sha256`、`scanStatus: pending` 和 `scanJobId`。用 `scanJobId` 查询 `GET /jobs/{jobID}`，再刷新案件文档列表，检查 `latestVersion.scanStatus`。
- 案件材料列表和详情中，`uploadedAt` 为首次上传时间，`latestUploadedAt` 为最近一次上传时间。列表中的 `latestVersion.uploadedAt` 与 `latestVersion.createdAt` 表示同一时间。时间格式为 RFC 3339 UTC，显示前用 `DateTime.parse(value).toLocal()` 转换。改名不会改变上传时间，`updatedAt` 只表示资料更新时间。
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

### 文档外发与转写

- `POST /ai/documents/{documentID}/external-file` 上传文档；请求必须显式传 `confirmed: true`，`purpose` 可省略，默认 `text_recognition`（`text_recognition`、`rich_layout_recognition` 或 `user_data`）。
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
- 管理员备份和恢复接口在客户端只显示给 `isAdmin: true` 的账号。

### 财务流水

- `POST /financial-entries` 登记收入或支出，`PATCH /financial-entries/{entryID}` 更正已有记录。发生日期使用 `occurredOn`（`YYYY-MM-DD`），金额使用最多两位小数的字符串，例如 `{"entryType":"income","amount":"120.50","occurredOn":"2026-12-01"}`。不再提交 `currency` 字段，否则返回 `400`。
- `GET /financial-entries?from=2026-12-01&to=2026-12-31` 可按发生日期筛选流水；开始和结束日期都计入，可只传一端。列表按日期倒序，最多 500 条。不再提供币种筛选。
- `GET /finance/summary?from=2026-12-01&to=2026-12-31` 返回区间内的收入 `income`、支出 `expense` 和净收支 `balance`（收入减支出）。两端日期都计入；省略时默认从 UTC 当前日期往前一个月到今天。汇总延续原人民币口径，历史外币流水保留原值，不自动折算。若 `excludedLegacyEntryCount` 大于零，请提示该区间有多少条历史流水未计入汇总。起始日期晚于结束日期返回 `400 INVALID_DATE_RANGE`。
- 财务导出使用 `POST /exports`，例如 `{"exportType":"financial_entries","filters":{"from":"2026-12-01","to":"2026-12-31"}}`。任务完成后通过 `GET /exports/{exportID}/content` 下载。新生成的 CSV 列为 `id,case_id,entry_type,amount,occurred_on,category,description`。列表与导出保留历史流水的原始金额，含未计入汇总的记录。升级前已生成的文件保持原样。

### 密钥管理

- 管理员通过 `GET /api/v1/admin/security/key` 查看密钥管理器模式和当前版本，不会返回任何密钥材料。
- `POST /api/v1/admin/security/key/rotate` 需要 `confirmed: true`；本地 AES-GCM 模式会返回受控错误，Vault Transit 模式才执行轮换。
- 更新 DeepSeek 配置时传 `clearApiKey: true` 可撤销已保存的 API Key；它不能和 `apiKey` 同时使用。

## 异步任务和取消

AI 运行、转写、导出、备份和恢复提交后返回 `202`，其中 `jobId` 用于 `GET /jobs/{jobID}`，业务详情需要 `runId`（AI 运行）或 `id`（其他资源）；客户端按退避策略轮询状态，处理 `queued`、`running`、`completed`、`failed`。AI 运行可调用 `POST /ai/runs/{runID}/cancel`。网络超时后不要自动创建第二个运行，优先查询原 ID。

通用轮询建议：0.5 秒、1 秒、2 秒、4 秒，最大间隔 5 秒；达到客户端总超时后保留资源 ID，允许用户手动刷新。

## Flutter model 字段约定

- UUID：字符串，使用 `UuidValue` 或普通 `String`。
- 时间点：RFC 3339 字符串，解析为 UTC `DateTime`。
- 日期：`YYYY-MM-DD` 字符串，不要按时间点解析后再本地化。
- 金额/数量：字符串，例如 `"1000.00"`；服务端会拒绝超过两位小数的金额。
- 可选 UUID、日期和时间：响应可能是 `null`，model 需要使用 nullable 字段。
- `scanStatus`：`pending`、`passed`、`failed`；只有 `passed` 才显示预览、下载或外发按钮。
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
