# Changelog

## Unreleased

- Store template bodies as editable rich-text document structures and generate genuine DOCX files when saving them to cases. Support font family, point size, bold runs, paragraph alignment and spacing, line spacing and optional continuous line numbers. Keep plain-text template input compatible.
- Restrict shared template management to admins, keep personal templates private to their owners, version template edits, and save edited bodies as scanned case documents. Apply migration `00028_shared_template_ownership.sql` before updating the API.
- Support administrator-managed shared templates and user-owned private templates, with editable version history and deletion. Save edited template content as a scanned TXT document in an owned case.
- Add email-verified password reset endpoints. Password reset uses the same Spug mail template, expires after 10 minutes, limits retries and resends, consumes codes once, and revokes all sessions after a successful reset. Apply migration `00027_password_reset_email_verifications.sql` before updating the API.
- Require Spug email verification for invited registration. Add expiring, single-use signup codes, failed-attempt and resend limits, and server-side template configuration. Phone-only signup is temporarily unavailable; login still uses identifier and password without a code. Apply migration `00026_signup_email_verifications.sql` before updating the API.
- Add DELETE operations for cases, clients, case parties, documents, calendar events, tasks, case matters and financial entries. Soft-delete cases, clients, documents and financial entries; delete the other resources directly. Keep owner and case-access checks and document the endpoints for clients.
- Apply migration `00025` before updating the API and Worker. Issue single-use invitation codes without an email restriction. Keep existing restricted codes valid for their original mailbox. Support email, phone and username for registration, sign-in and collaborator lookup. Confirm phone and username changes with the current password and revoke all sessions.
- Let case owners reopen closed cases and show the first and latest document upload times. Retire the conflict-check endpoint while preserving historical records.
- Remove currency fields from ledger requests, responses and new financial CSV files. Keep legacy amounts and report how many entries were excluded from the previous default summary unit.

- Prefer official DOCX and fall back to WPS or PDF. Opening a catalog entry queues the download and text indexing; law searches can return matching article numbers and excerpts. Apply migration `00024` before starting the updated API and Worker.
- Expand case intake with case numbers, hearing dates, parties and client links. Add upcoming hearings, yearly and monthly case counts, and a client's linked-case list.
- Add shared and personal navigation with account-level favorites, ordering and visibility. Bootstrap the first lawyer with management permission; use `isAdmin` in clients instead of `role=admin`.
- Keep finance focused on income and expense entries with date filtering and summaries. Remove bill, line-item and payment routes; retain existing database records.
- Add administrator-triggered FLK catalog imports, rate-limited batch jobs with a resumable page number, and on-demand PDF or DOCX originals. FLK access is enabled by default and can be disabled with `JURIONA_FLK_ENABLED=false`. See [Flutter integration](docs/flutter.md#法规目录与原版预览) and [OpenAPI](docs/openapi.yaml). Apply migrations `00019` through `00023` when upgrading from `00018`.

- Limit combined draft attachments (20 MiB) and complete encoded messages (28 MiB) separately. Report HTTP 413 with distinct codes for attachment, message and SMTP provider limits. Serialize concurrent additions and preserve drafts on a size rejection.

- Check post-login IMAP capabilities and identify Juriona on supported NetEase servers before opening the inbox read-only for message lists and details.

## v0.3.0 - 2026-12-25

### Account settings

- Add password-confirmed login email and password changes. Revoke all sessions on success and serialize concurrent logins against credential updates.
- Add private avatar upload, replacement, retrieval and deletion. Migration `00015` stores re-encoded images in PostgreSQL. User responses include `hasAvatar`.

### Plain chat

- Add six authenticated `/ai/chats` operations, private PostgreSQL history (migration `00014`), title management, synchronous JSON and streaming SSE replies. Each turn uses the signed-in user's enabled DeepSeek profile with no Agent tools or memory.
- Document chat in Swagger UI, OpenAPI and the Flutter guide. Cover per-user credentials, conversation context, interrupted streams and concurrent sends with provider mocks and PostgreSQL tests.

### API and background work

- Queue AI runs for the worker and return both run and job IDs. Use account defaults for omitted thinking settings and persist the selected model for execution.
- Return scan job IDs on document uploads. Track OCR and transcription outcomes, validate case links, and add migrations `00012` and `00013` for integrity constraints and worker results.
- Support partial case and client updates. Tighten email, request ID, date range and calendar validation, and protect the last active administrator.
- Update collaboration checks, mail draft handling and backup status reporting. Backup details expose `artifactsReady` instead of server paths.

### Setup and documentation

- Include the API, worker, migration and administrator command sources in Git. Update Compose secret initialization and document administrator bootstrap and local configuration.
- Sync OpenAPI and the Flutter guide with current request fields, response IDs, SSE completion handling and administrator permissions. Add a PostgreSQL integration test for external job results.

### Upgrade

- Back up the database before deploying. Apply `00014_plain_chat.sql` and `00015_user_avatar.sql` before starting the updated API. Authentication queries now require `users.avatar`. Compose runs migrations automatically; standalone deployments should run `juriona-migrate -command up`.
- Login email changes do not verify mailbox ownership. Plain chat stores conversation text in PostgreSQL; API keys remain encrypted.

## v0.2.0 - 2026-12-21

### Agent Runtime

- Embedded the official `trpc-agent-go v1.13.0` orchestration capabilities into Juriona AI Runs.
- Added `agentMode` support for:
  - `coordinator`
  - `chain`
  - `parallel`
  - `cycle`
  - `team`
  - `swarm`
  - `graph`
  - `workflow`
  - `a2a` optional build mode
  - `codex`
  - `claude_code`
- Added AgentTool delegation, Team coordination, Swarm handoff, GraphAgent workflows, Dynamic Workflow sandbox execution, Planner, Explorer preset, and sandbox CodeExecutor integration.
- Added PostgreSQL backed tRPC Agent sessions and memories.
- Connected official Memory Tools to Juriona's `ai_memories` table:
  - `memory_add`
  - `memory_update`
  - `memory_delete`
  - `memory_clear`
  - `memory_search`
  - `memory_load`
- Added automatic memory extraction using the official memory extractor and persisted extracted memories in the same user-visible memory store.
- Persisted `agent_mode` on `ai_runs` and exposed it in AI Run responses.
- Added optional A2A adapter build files. Default builds remain offline-compatible; A2A builds require the additional `trpc-a2a-go` dependency and `-tags a2a`.

### Authorization and data access

- Restricted case detail updates to case owners.
- Restricted matter and party updates to case owners.
- Rechecked soft-deleted case status in collaboration access queries.
- Rechecked document, attachment, OCR, transcription, mail draft, and external-file access after collaboration revocation.
- Added document storage-root path validation to prevent `../` path escapes.
- Added legal article ownership validation so an article must belong to the selected legal document.
- Added duplicate legal-link conflict responses.
- Added client type, case business type, case stage, planner, date, visibility, and status validation.

### AI, documents, and transcription

- Removed the legacy duplicate DeepSeek streaming execution path in favor of the unified Agent Runtime.
- Added AI Base URL validation for HTTPS, localhost, loopback, private, link-local, unspecified, and multicast addresses.
- Made AI Run cancellation return the actual persisted final status.
- Added document OCR idempotency for active jobs.
- Added safe storage path checks for documents, OCR, ASR, exports, and mail attachments.
- Made transcription saving write to case matters using a durable transcription link.
- Added transaction handling for saving transcription text to events and case matters.
- Added migration `00010_api_integrity_fixes.sql`.
- Added migration `00011_transcription_case_links.sql`.

### Background jobs and concurrency

- Added job lease tokens and heartbeat renewal.
- Prevented expired workers from overwriting results produced by a newer worker.
- Added a default worker concurrency limit of four jobs.
- Improved job claim error handling and timeout finalization.
- Added export type and filter validation for date and case status filters.
- Updated export failures and removed incomplete export files.
- Stopped exposing internal server file paths in export responses.
- Added backup root containment checks to prevent attachment and backup directory recursion.
- Added backup archive link rejection and restore artifact validation improvements.
- Added last-administrator protection with transactional locking.

### Mail and external side effects

- Added mail draft `sending`, `sent_unknown`, and send-token state handling.
- Prevented concurrent sends for the same draft.
- Added a manual `resolve-sent` route for cases where SMTP accepted the message but local status persistence failed.
- Revalidated document ownership, case access, scan status, download permission, deletion status, and storage paths before sending draft attachments.
- Added SMTP connection and operation timeouts.
- Moved the mail confirmation check before credential loading for direct mail sends.

### Billing and calculators

- Preserved bill row locking for item and payment mutations.
- Rejected voiding a paid bill.
- Added calculator amount bounds to prevent integer overflow.
- Added client type validation for client creation and updates.

### Verification

- `go test ./...` passes.
- `go vet ./...` passes.
- `git diff --check` passes.
- Real PostgreSQL, SMTP, IMAP, DeepSeek, Vault, Docker Compose, and `-tags a2a` integration require the corresponding deployment services and dependencies.

## v0.1.0-alpha

- Initial Juriona backend release.
