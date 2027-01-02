# 智律通 Juriona

## 项目介绍

智律通是面向律师和律所的办案管理后端。律师可以围绕案件管理当事人、材料、期限和费用，按案邀请同事协作，并使用自己的 DeepSeek 和邮箱账号处理咨询与往来邮件。

项目使用 Go 和 PostgreSQL，为 Flutter 等客户端提供服务。[接口文档](docs/openapi.yaml)和 [Flutter 对接指南](docs/flutter.md)包含请求示例。AI 分析、法规检索和费用计算结果仅供参考，需由执业律师复核。

## 功能介绍

| 功能 | 可以做什么 |
| --- | --- |
| 账号与协作 | 首次部署自动创建有管理权限的律师；管理员生成一次性邀请码。新注册必须通过 Spug 邮件验证码验证邮箱，找回密码也需要邮箱验证码；手机号和用户名可作为附加登录标识；登录只需账号标识和密码。律师可修改昵称、头像、登录邮箱、手机号、用户名和密码。案件所有者按案授权，私人备注、独立客户档案和财务信息保持私有。 |
| 案件与日程 | 管理案件阶段、办理事项、当事人和客户，支持结案和重新办理，跟踪开庭日程和待办期限。 |
| 常用导航 | 管理员发布默认导航；用户可添加个人导航、收藏、隐藏或排序，设置随账号同步。 |
| 文档与邮件 | 查看首次及最新上传时间，管理文件版本、共享和下载权限，查看收件箱，编写草稿并附加案件文档。 |
| AI 辅助 | 普通聊天支持多轮追问和流式回复，只使用当前对话文本。Agent 可在授权范围内处理案件任务，支持文档识别、录音转写和人工确认写入。 |
| 财务与法律工具 | 登记收支流水并按日期汇总，查阅法规和资讯；管理员可预设全员文书模板，用户可维护私有模板，使用字体、字号、加粗、行距和行号等格式并保存为 DOCX 案件文档。计算诉讼费、保全费和迟延履行利息。 |
| 数据管理 | 导出业务数据，查看审计记录，创建加密备份并在隔离环境中验证恢复。 |

## 当前版本部署

以下步骤适用于当前 `main` 分支。从项目根目录执行，选择一种部署方式即可。**升级已有实例前，先备份数据库、附件和密钥，保留原有 `.env`。**

### Docker Compose（推荐）

安装 Docker 和 Compose v2。首次部署可在 `.env` 中设置 `JURIONA_INITIAL_LAWYER_EMAIL` 为自己的邮箱，默认是 `lawyer@juriona.local`。开放邀请注册前，还需在 `.env` 中设置 Spug 邮件验证码模板编码 `JURIONA_SPUG_MAIL_TEMPLATE_CODE`，并按 Spug 文档将服务器出口 IP 加入邮件接口白名单。准备配置并启动服务：

```bash
cp -n .env.example .env
# 如需使用自己的邮箱，先编辑 .env 中的 JURIONA_INITIAL_LAWYER_EMAIL。
docker compose up -d --build
docker compose ps -a
```

`secrets-init` 和 `migrate` 显示 `Exited (0)` 表示执行成功。API 在数据库还没有具备管理权限的律师时自动创建第一个账号。初始随机密码保存在 `juriona-secrets` 卷中，可在部署机器上读取：

```bash
docker compose exec api cat /run/juriona/secrets/initial-lawyer-password
```

使用设置的邮箱和初始密码登录后，可以在个人设置更换密码。密码文件仅用于初始化，不会随账号改密而变化。升级时重新执行 `docker compose up -d --build`；原管理员会转为有管理权限的律师，继续使用原邮箱和密码。

### 本机部署

准备 Go 1.23+ 和 PostgreSQL 17，先创建数据库，并确保迁移账号能创建 `pgcrypto` 和 `pg_trgm` 扩展。首次部署时将 `.env.example` 复制为 `.env`，填写实际的 `JURIONA_DATABASE_URL` 和稳定的随机 `JURIONA_ENCRYPTION_KEY`。启用邀请注册前，将 Spug 模板编码配置到 `JURIONA_SPUG_MAIL_TEMPLATE_CODE`，并将服务器出口 IP 加入 Spug 邮件接口白名单。以下命令使用 Bash：

```bash
set -a
source .env
set +a
go run ./cmd/juriona-migrate -command up
go run ./cmd/juriona-migrate -command status
```

确认最新迁移 `00028_shared_template_ownership.sql` 已显示应用时间。在当前终端运行 `go run ./cmd/juriona-api`，API 会在首次启动时创建具备管理权限的律师，并将随机初始密码写入 `./data/initial-lawyer.secret`。可用 `JURIONA_INITIAL_LAWYER_EMAIL` 和 `JURIONA_INITIAL_LAWYER_PASSWORD_FILE` 指定邮箱和密码文件路径；若该路径已有密码文件，则使用其中的密码。已有具备管理权限的账号时，API 不会创建账号或重写密码。

另开终端，进入项目根目录，按上面的步骤加载同一份 `.env`，运行 `go run ./cmd/juriona-worker`。

Worker 可直接提取 DOCX 法规正文。需要为二进制 WPS/DOC 和带文字层的 PDF 建索引时，请为本机 Worker 安装 `soffice`（LibreOffice Writer）和 `pdftotext`（Poppler）。Compose 镜像已包含这两个程序。

### 验证与生产配置

默认端口为 `9852`。打开[健康检查](http://localhost:9852/healthz)确认服务可用，再打开[在线接口文档](http://localhost:9852/docs)。Compose 可通过 `JURIONA_HTTP_PORT` 修改宿主机端口，本机部署使用 `JURIONA_HTTP_ADDR`。

生产环境请启用 HTTPS，限制数据库访问和跨域来源，设置 `JURIONA_ENV=production`、`JURIONA_SECRET_MANAGER=vault`，并为 API 和 Worker 配置同一套 Vault Transit 参数：`VAULT_ADDR`、`VAULT_TOKEN`、`VAULT_TRANSIT_KEY`。请妥善保管密钥并定期验证备份。普通聊天记录以明文保存在数据库中。

## 常见问题

**如何注册律师账号？**

首次部署自动创建一个有管理权限的律师。该律师登录后可创建不绑定邮箱的一次性邀请码。受邀律师先用邀请码和邮箱申请验证码，再提交邀请码、验证后的邮箱、验证码、昵称和密码注册；手机号和用户名可选。默认没有管理权限。升级前签发的限邮箱邀请码仍需使用原邮箱。手机号注册目前不开放。

**如何找回密码？**

在登录页提交邮箱到 `POST /api/v1/auth/password-resets`，收到验证码后调用 `POST /api/v1/auth/password-resets/confirm` 提交邮箱、6 位验证码和新密码。成功后所有设备的登录会话失效；登录本身不需要验证码。

**原有财务数据如何处理？**

新流水和 CSV 不再提供币种字段。旧流水保留原金额，汇总沿用人民币口径并返回未计入汇总的历史流水笔数。若原账本有多种币种，升级前请保留一份带原币种的导出用于核对。

**升级后无法登录，或提示缺少 `users.avatar`，怎么办？**

检查迁移是否应用到了 API 实际连接的数据库。Compose 部署运行 `docker compose logs migrate` 查看失败原因；本机部署核对数据库地址后重新执行上面的 `up` 和 `status` 命令。

**为什么普通聊天能用，Agent、文件扫描或转写却一直排队？**

普通聊天由 API 直接处理，后台任务需要 Worker。用 `docker compose logs --tail=100 worker` 检查日志。本机部署请确认两个进程使用同一数据库、密钥和文件目录。使用 AI 功能还需在个人设置中启用自己的 DeepSeek 密钥和模型。

**邮箱无法收信，或附件发送失败，怎么办？**

请先在邮箱服务商处开启 IMAP 和 SMTP，并使用邮箱授权码。发送附件时，先将扫描通过且有权下载的文档添加到草稿。附件合计默认上限为 20 MiB，编码后整封邮件为 28 MiB，分别由 `JURIONA_MAX_MAIL_ATTACHMENT_BYTES` 和 `JURIONA_MAX_MAIL_MESSAGE_BYTES` 控制。服务商限制可能更低，遇到大小超限提示可压缩文件或分批发送。

**如何停止容器并保留数据？**

使用 `docker compose down`。不要加 `-v`，该选项会删除数据库、附件、备份和密钥所在的卷。
