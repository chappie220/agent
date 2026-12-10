# Project Checkpoint — new-agent

Updated: 2026-12-10 (Agent Runtime Reliability & Autonomy slice committed as `4ca77f17a9595d6812bf834bac55dcbbad6e4cb8`; GitHub Actions run `48528685624` passed on the exact commit; no local compile/tests; physical Pi 5 and live-target checks remain pending. Telegram private-chat task/approval integration committed as `ac1d4c72cd70f12b6423a4bf2d2ab72e766c6908`; GitHub Actions run `48473999655` passed; CI-generated `go.sum` committed as `44d08f8c57c6f89781091e45f57e53c9a709504a`; follow-up run `48474227150` passed. No local compilation/tests per user override; no live Telegram bot/token test. Prior M4 Decisions API migration `172929f59475bdf63381be897ef8a4e0da102639` passed run `48464647388`; live OpenAI Decisions API credential validation remains unverified and V1 remains incomplete. M4 baseline `1e20c01de2227a0fdf16c0ce34da4657ca639a70` passed run `48457177082`; M3 `20253245472abba4f661eb1c30b3c9b6f97e51b5` passed run `48451612263`.)  
Host: Alpine Linux v3.24.4 (`aarch64`, `6.18.64-0-rpi`, 1984 MiB RAM, ~496 MiB exec ceiling)  
Toolchains present on host (not invoked for compilation/tests/browser per user override): `go1.26.11 linux/arm64`, `node v24.22.3`, `npm 11.12.1`, `sqlite3 3.53.4`, `chromium 158.0.8127.36`

## Mandatory User Override & Publishing Constraints

- **DO NOT COMPILE / TEST / LAUNCH BROWSER LOCALLY**: Never run `go build`, `go test`, `go vet`, `go mod`, `npm/pnpm/yarn install/build/test/typecheck`, `vite`, `tsc`, `make`, or Chromium/Playwright/chromedp on this host.
- **Remote CI Only (Gated by Parent Task / User Authorization)**: Builds, tests, MCP fixture protocol checks, and real headless Chrome tests are defined in `.github/workflows/ci.yml` for GitHub Actions. Git commit/push and workflow dispatch are handled by the parent task.
- **Memory & Process Discipline**: Single serial agent only; no subagents, no Chromium/browser runs, no OpenClaw Gateway credentials or private tool servers accessed.

## Milestone Status

- [x] **M0**: Pinned reference repos (`Octopus-SI-OS@1329389`, `openclaw@92a58b6`, `hermes-agent@d294e7c`) and wrote `docs/reference-audit.md`.
- [x] **M1**: Web goal → persistent task → configurable provider → tool execution → artifact verification → web display (**fixture-backed CI verified on commit `4ba4b0b6be96152e6ce7b92b8a3d35b90cb1e2f4`, run `48444548900`; live-provider credential validation remains outstanding**).
- [x] **M2**: Parent-child subtask lifecycle, persistent cron scheduler, recovery/event/cancel boundaries & deterministic tests (**passed remote CI on commit `e249a704cc6287330bfce7c253902e5f0da30a2f`, run `48447559648`; no local build/test**).
- [x] **M3 software vertical slice** *(final code + dependency lockfiles verified on commit 20253245472abba4f661eb1c30b3c9b6f97e51b5, full Actions run 48451612263 passed. First run 48450457163 caught a chromedp API mismatch, fixed before passing runs 48450744822 and 48451612263. V1 NOT complete: live targets/deployment and browser egress hardening remain)*:
  - Implemented in this turn: Persona CRUD/active uniqueness/import-export, SQLite Memory CRUD/bounded Chinese search/correction/soft-delete, Progressive Skills metadata/on-demand body/versioning/failure counter/rollback/dir-sync, official Go MCP SDK (`github.com/modelcontextprotocol/go-sdk v1.8.0`) stdio client + deterministic MCP fixture, `chromedp` (`github.com/chromedp/chromedp v0.24.1`) SSRF-guarded browser tool + CI headless Chrome test, Web UI panels, and Alpine OpenRC / Debian ARM64 systemd / WAL backup-restore deployment docs.
- [x] **M4 tool execution review & approval gate (Decisions API migration — fixture-backed CI verified)** *(committed as `172929f59475bdf63381be897ef8a4e0da102639`, parent `091dd884223bd271d0c1f8ff05a7b33ab18aa126`, passed GitHub Actions run `48464647388`; prior M4 baseline `1e20c01de2227a0fdf16c0ce34da4657ca639a70` passed run `48457177082`; NOT compiled/built/tested locally; live OpenAI Decisions API credentials/calls NOT verified and V1 remains INCOMPLETE)*:
  - Mandatory central gate inside `tools.Runner.Run` for `exec_cmd` and `browser_interact` only (preserving M1-M3 behavior and `ActionID` idempotency).
  - Direct OpenAI Decisions API (`POST https://api.openai.com/v1/decisions`, default and sole supported model `gpt-6-luna`, input-priced with zero output tokens, no redirects, no unsupported fields, env-only key/model, fail-closed on unsupported model or any config/API/timeout/refusal/malformed error).
  - Single 6-level `score` question (`risk`, indices `0..5` mapped via `riskPercent = score * 20` to `0..100`) plus fixed 6-option `choice` question (`risk_category`) for deterministic approval/audit rationale without free-form text.
  - Risk threshold semantics: `riskPercent <= 60` (`score <= 3.0`) auto-allows exact payload; `riskPercent > 60` (`score > 3.0`) persists a pending approval bound to `(TaskID, ActionID, ToolName, SHA-256(argsJSON))` and waits up to 5 minutes (default deny at `now >= expires_at`, cancel, or restart; single-use approval executes exact payload once without a second review; no replay or mutated args).
  - Explicit operator opt-in bypass mode `NEW_AGENT_TOOL_REVIEW_MODE=full_access` (default `review`), audited via `tool.review` events without logging raw args or secrets.
- [x] **Telegram private-chat task & approval integration** *(committed as `ac1d4c72cd70f12b6423a4bf2d2ab72e766c6908`; CI-generated Go checksums in `44d08f8c57c6f89781091e45f57e53c9a709504a`; runs `48473999655` and `48474227150` passed; NOT compiled/tested locally; no live Telegram bot test)*:
  - Private-chat long polling via `github.com/go-telegram/bot v1.31.1` (no public webhook), disabled unless both `NEW_AGENT_TELEGRAM_BOT_TOKEN` and strict comma-separated `NEW_AGENT_TELEGRAM_ALLOWED_CHAT_IDS` are set and valid.
  - Silently ignores non-private chats, non-allowlisted chat IDs, and bot-authored messages; scrubs bot tokens from all logs/errors; sends bounded plain-text replies (<= 4096 UTF-16 code units) with context cancellation and retry/backoff.
  - Per-chat session isolation (`telegram:<chat_id>`), durable update idempotency (`telegram:<chat_id>:update:<update_id>`), full command surface (`/start`, `/help`, ordinary text / `/task <goal>`, `/tasks`, `/status <id>`, `/pause <id>`, `/resume <id> [instruction]`, `/cancel <id>`, `/instruct <id> <text>`, `/approvals`, `/approve <id>`, `/reject <id>`), strict task & approval session ownership checks, and Store event routing for pending approvals and terminal top-level task status only to the owning allowlisted chat.
- [ ] **P0 Production Reliability, Security, Provider & Release Hardening (Responses API, Origin Credential Isolation, Server-Side Acceptance Rules, Bounded `exec_cmd`, Hardened `http_fetch`, Memory ACLs, Web Defaults, Alpine Deploy Scripts & CI E2E)** *(implemented in workspace on top of baseline `a81fe750a281364617d157af946cf74d1f18b74f`; NOT compiled/built/tested locally per user override; parent GitHub API publish & remote GitHub Actions verification pending)*:
  - **P0.1 Provider correctness (`internal/provider/responses.go`, `internal/provider/capabilities.go`, `internal/provider/provider.go`, `internal/provider/responses_test.go`)**: Native OpenAI Responses API provider (`POST /responses`) with flat tools, typed `input` items (`message`, `function_call`, `function_call_output` preserving `call_id`), configurable `reasoning.effort` (default `medium` for OpenAI `gpt-6-luna`), and fail-closed SSE/non-stream JSON validation (malformed/truncated/incomplete/failed/refusal). Explicit Chat Completions with OpenAI `gpt-6-luna` + tools sends `reasoning_effort: "none"` only there; non-OpenAI compatible providers never receive OpenAI-only reasoning parameters.
  - **P0.2 Credential origin isolation (`internal/provider/origin.go`, `internal/store/migrations.go` v7, `internal/store/provider_creds.go`, `internal/runtime/runtime.go`, `internal/api/server.go`, `internal/runtime/provider_isolation_test.go`)**: Strict `NormalizeOrigin` (http/https only, effective port, rejects userinfo/query/fragment/metadata), SQLite `provider_credentials` scoped by `(provider_name, origin)`, env-over-SQLite precedence without combining an OpenAI env key with a custom SQLite proxy URL, and sanitized public config API (`origin`, `resolved_protocol`, `credential_source`, `env_key_conflict`, never `api_key`).
  - **P0.3 Server-side immutable acceptance rules (`internal/domain/criteria.go`, `internal/store/migrations.go` v7 `task_acceptance_rules`, `internal/store/evidence.go`, `internal/tools/tools.go`, `internal/runtime/runtime.go`, `internal/runtime/acceptance_rules_test.go`)**: Immutable structured rules (`file_exists`, `file_contains`, `file_sha256`, tightly bound `test_result`, and `unknown` which never auto-passes) derived server-side from user-authored criteria at task creation time. Tool args are claims only; both `verify_file` and `runtime.evaluateExecutionCompletion` re-verify exact workspace-relative path, content/hash/identity, same task, and current on-disk bytes via `os.Root`. Includes exact regression (`notes.txt` with `x` cannot satisfy `report.txt contains PASS`).
  - **P0.4 `exec_cmd` resource bounds & minimal env (`internal/tools/exec_cmd.go`, `internal/tools/exec_bounds_test.go`)**: Hard stdout/stderr/drain/output/error/artifact/DB caps, drained pipes preventing child deadlock, process-group kill (`Setpgid: true` + `syscall.Kill(-pgid, SIGKILL)`) on over-limit and timeout, and minimal allowlisted child environment (no API/proxy/auth/Telegram secrets).
  - **P0.5 SSRF, Memory ACLs, Startup Log Hygiene & OpenRC `0600` (`internal/tools/http_fetch.go`, `internal/tools/http_fetch_test.go`, `internal/store/memories.go`, `internal/runtime/m3_tools.go`, `internal/api/m3_handlers.go`, `internal/runtime/memory_acl_test.go`, `internal/api/p0_security_test.go`, `cmd/new-agent/main.go`, `deploy/openrc/new-agent.initd`)**: `http_fetch` enforces http(s)-only, IPv4/IPv6 private/loopback/link-local/metadata/CGNAT/NAT64 blocking, redirect validation & cap, disabled proxy bypass (`Proxy: nil`), and DNS-rebinding defense (direct validated-IP dial with preserved TLS `ServerName`). `memory_search`, `memory_save`, `memory_delete`, and session-scoped `/api/memories` enforce strict session/owner isolation (shared `global` requires explicit `NEW_AGENT_ALLOW_SHARED_GLOBAL_MEMORY=true`). Pairing code/OTP/token removed from normal startup logs (auto-generated code written to `0600` `pairing.code`). OpenRC `start_pre()` fails closed unless `/etc/new-agent/new-agent.env` has mode `0600`.
  - **P0.6 Web new-task defaults (`web/src/taskMode.ts`, `web/src/App.tsx`, `web/src/types.ts`, `web/src/api.ts`, `web/tests/taskMode.test.mjs`)**: Web UI defaults new messages to `conversation`; explicit `execution` selection creates persistent execution tasks with acceptance criteria/constraints; preserves legacy API/store/migration compatibility.
  - **P0.7 Benchmark env typo fix (`deploy/scripts/benchmark-pi5.sh`, `internal/config/config_test.go`)**: Fixed `NEW_AGENT_MAX_AGENT_TURNS` typo to `NEW_AGENT_MAX_TURNS`, updated execution benchmark criteria to concrete structured `bench_<idx>.txt contains ...` rules, and added config regression tests.
  - **P0.8 Alpine ARM64 deploy scripts, EN/ZH docs & Release workflow (`deploy/scripts/{install,upgrade,restore,uninstall}-alpine-arm64.sh`, `README.md`, `docs/deployment-zh.md`, `.github/workflows/release.yml`)**: Idempotent scripts with arch/root/SHA-256/permission validation, backup & automatic rollback on failure, `--dry-run`, data retained by default on uninstall (explicit `--purge-data --confirm-purge` required), plus reproducible tag-triggered (`v*`) static ARM64 release tarball + `SHA256SUMS`.
  - **P0.9 Expanded CI E2E workflow (`deploy/scripts/ci-e2e-harness.py`, `.github/workflows/ci.yml`)**: Runs real compiled `new-agent` process against local mock LLM covering auth & log hygiene, negative + positive strict file verification, multi-turn conversation, graceful SIGTERM restart with SQLite persistence, malformed/truncated SSE errors, `exec_cmd` output limit & cancellation, plus a 20-task synthetic benchmark uploading sanitized logs and benchmark JSON artifacts (local mock/fixture checks only, not live OpenAI/Telegram/public-sites/physical-Pi).

- [x] **Agent Runtime Reliability & Autonomy (completion-evidence ledger, task modes, provider SSE integrity, session-scoped conversation context, `os.Root` symlink confinement, and Pi 5 benchmark harness)** *(committed as `4ca77f17a9595d6812bf834bac55dcbbad6e4cb8`; exact-head GitHub Actions run `48528685624` passed; NOT compiled/tested locally per user override; physical Pi 5 and live-target validation remain pending)*:
  - Provider SSE and non-stream JSON response integrity (`internal/provider/provider.go`, `internal/provider/provider_test.go`): preserves `decodeSSEStream(r io.Reader, onDelta func(string))` streaming callback while rejecting missing `[DONE]`, missing/abnormal `finish_reason`, empty responses, malformed/truncated JSON, trailing JSON data, oversized payloads, read errors, negative tool-call indices, and incomplete/malformed tool calls without leaking response payloads.
  - Explicit task modes (`conversation` vs `execution`) persisted via additive SQLite migration v6 (`tasks.mode DEFAULT 'execution'`) and exposed through domain/store/API/Telegram/Web UI; legacy rows and callers omitting `mode` default to `execution`; Telegram plain text creates `conversation` tasks while `/task` creates `execution` tasks.
  - Removed blanket exit-0 verification from `exec_cmd`: command logs remain unverified `command_log` artifacts and never satisfy completion evidence solely from exit code 0.
  - Added additive SQLite `completion_evidence` ledger (`internal/store/evidence.go`) enforcing same-task verified non-`command_log` artifact identity, path/SHA-256 match, and exact normalized acceptance-criterion binding; extended `verify_file` with optional `criterion` argument while keeping legacy calls source-compatible.
  - Enforced strict execution completion gate in `internal/runtime/runtime.go`: conversation tasks may complete on valid non-empty assistant text; execution tasks never complete from prose alone (even with empty criteria), require current on-disk SHA-256 verification via `os.Root`-confined streaming revalidation (`artifactFileMatchesSHA256`) for every parsed criterion (or at least one explicit verified non-`command_log` artifact when criteria are empty), record failed verify steps + precise feedback across existing step/token/tool budgets (no premature single-nudge abort), and report budget exhaustion truthfully with unsatisfied blockers.
  - Session-scoped conversation context (`internal/store/store.go`, `internal/context/builder.go`): added `Store.ListConversationMessagesBySession` (newest N conversation-mode messages in the session in chronological order, excluding execution-mode tasks and other sessions) with leading assistant tool-call / tool-result pair boundary preservation (`preserveLeadingToolPair` for both `ListConversationMessagesBySession` and `ListMessagesByTask`); `Context.Builder.Build` uses session conversation history for conversation tasks while keeping execution tasks strictly task-isolated.
  - Go 1.26 `os.Root` symlink confinement across tools, artifact download API, and completion revalidation:
    - `internal/tools/tools.go`: hardened `file_read`, `file_write`, `verify_file`, and `file_search` via `os.OpenRoot`, enforcing regular-file checks (`Mode().IsRegular()`), a 10 MiB read cap, and `os.SameFile` identity verification between open `*os.File` handles and workspace paths.
    - `internal/api/server.go`: replaced lexical `isAllowedArtifactPath` + `os.Open` in `GET /api/artifacts/{id}/content` with `os.Root`-confined `openArtifactFile` across configured workspace/artifacts roots (`Store.ArtifactsDir()`), rejecting escaping symlinks and non-regular files with HTTP 403.
    - `internal/runtime/runtime.go`: replaced direct `os.ReadFile` in completion SHA-256 revalidation with `os.Root`-confined streaming `artifactFileMatchesSHA256` requiring regular files inside allowed workspace/artifact roots.
  - Raspberry Pi 5 (2GB ARM64) benchmark harness (`deploy/scripts/benchmark-pi5.sh`, `docs/deployment.md` Section 10): runs a prebuilt ARM64 binary (no local compilation) capturing host arch/RAM, `VmHWM` and sampled `VmRSS` peak RSS, wall time, `/api/health` / pair / snapshot timing, per-task `min`/`p50`/`p95`/`max`/`mean` latency, and throughput. Defaults to `--workload synthetic` (local stdlib Python OpenAI-compatible SSE mock LLM; no API keys required) with explicit `workload_kind` and synthetic disclaimer; supports optional `--workload live` and `--dry-run`; validates positive task/concurrency values, port ranges, and synthetic port separation. **The harness has not been executed on physical Pi 5 hardware.**

## Exact Files Changed in Reliability, Confinement & Benchmark Slice (2026-12-10; Exact-Head Remote CI Passed: `4ca77f17a9595d6812bf834bac55dcbbad6e4cb8` / run `48528685624`)

### Added
- `internal/domain/criteria.go` & `internal/domain/criteria_test.go`: `NormalizeTaskMode`, `DefaultTaskMode`, conservative acceptance-criteria parser (`ParseAcceptanceCriteria`, `NormalizeCriterionText`, `CriterionFingerprint`, `MatchAcceptanceCriterion`), and unit tests (`TestNormalizeAndDefaultTaskMode`, `TestParseAndMatchAcceptanceCriteria`).
- `internal/store/evidence.go`: `RecordCompletionEvidence` (validating task existence, exact criterion match, same-task verified non-`command_log` artifact, and persisted path/SHA-256 match) and `ListCompletionEvidence`, emitting `evidence.recorded` events.
- `internal/provider/provider_test.go`: SSE and non-stream JSON response integrity unit tests (valid text + `onDelta`, fragmented multi-index tool calls, valid non-stream JSON, and negative/read-error/no-payload-leakage cases).
- `internal/tools/workspace_confinement_test.go`: `TestWorkspaceSymlinkConfinement` covering outside file symlinks, outside symlink parents for new files, safe relative in-workspace symlinks, and `file_search` confinement.
- `deploy/scripts/benchmark-pi5.sh`: POSIX `/bin/sh` + stdlib Python Raspberry Pi 5 (2GB ARM64) resource/performance benchmark harness (`--workload synthetic` default without live credentials, optional `--workload live`, `--dry-run`; input validation plus CI-only `sh -n`, AST parsing of both embedded Python blocks, and dry-run smoke check; benchmark workload not executed locally or on physical Pi 5).

### Edited
- `.github/workflows/ci.yml`: Added GitHub Actions checks for benchmark shell syntax, both embedded Python blocks, and its dry-run configuration.
- `internal/provider/provider.go`: Enforced SSE and non-stream JSON completion/frame/tool-call integrity with bounded response sizes and preserved `onDelta` streaming.
- `internal/domain/models.go`: Added `TaskMode` (`conversation`, `execution`), `Task.Mode`, `CriterionSpec`, and `CompletionEvidence`.
- `internal/store/migrations.go`, `internal/store/store.go`, `internal/store/schedules.go`: Added migration v6 (`completion_mode_and_evidence_ledger`: `tasks.mode` default `'execution'` + `completion_evidence` table/indexes), `Store.ArtifactsDir()`, `ListConversationMessagesBySession`, `preserveLeadingToolPair`, and wired `mode` through task creation, scanning, and scheduled runs.
- `internal/tools/tools.go`: Removed blanket `Verified: true` from `exec_cmd`; extended `verify_file` with optional `criterion` argument; hardened `file_read`, `file_write`, `verify_file`, and `file_search` with `os.Root`, regular-file checks, 10 MiB read cap, and `os.SameFile` identity verification.
- `internal/runtime/runtime.go`: Added `SubmitGoalInput.Mode`; replaced single-nudge `hasVerifiedArtifact` with `evaluateExecutionCompletion` and `os.Root`-confined streaming `artifactFileMatchesSHA256`; enforced mode semantics, per-criterion ledger + current on-disk SHA-256 validation, repeated feedback across existing budgets, and truthful budget-exhaustion failure reporting.
- `internal/context/builder.go`: Used session-scoped conversation history for `conversation` tasks while keeping `execution` tasks task-isolated; preserved tool-call/result pairs defensively; injected task mode, enumerated acceptance criteria with satisfaction status, exact `verify_file` `criterion` instructions, non-fabrication blocker rules, and completion evidence ledger summary.
- `internal/api/server.go`: Wired optional `mode` validation/defaulting in `POST /api/tasks`, exposed `evidence` in `GET /api/tasks/{id}`, and hardened `GET /api/artifacts/{id}/content` with `os.Root`-confined `openArtifactFile`.
- `internal/telegram/service.go`: Routed Telegram plain text to `conversation` mode and `/task <goal>` to `execution` mode while preserving per-chat session isolation and update idempotency; updated status/help formatting.
- `web/src/types.ts`, `web/src/api.ts`, `web/src/App.tsx`: Added `TaskMode` and `CompletionEvidence` types, task mode selector (`execution` default) and multi-line criteria textarea in goal creation form, mode badges, `evidence.recorded` SSE listener, and Completion Evidence inspector section.
- `docs/deployment.md`: Added Section 10 documenting Raspberry Pi 5 (2GB ARM64) benchmark usage, requirements (prebuilt ARM64 binary + `python3` + Linux `/proc`), and synthetic-vs-live distinction.
- Existing tests updated/extended (code only; **NOT executed locally; exact-head remote CI run `48528685624` passed**):
  - `internal/store/store_test.go`: `TestTaskModeMigrationAndDefaultCompatibility`, `TestCompletionEvidenceLedgerValidation`, `TestListConversationMessagesBySessionWindowAndToolPairBoundary`
  - `internal/tools/m4_review_test.go`: `TestExecCmdCommandLogNeverVerifiedAndVerifyFileCriterionBinding`
  - `internal/tools/workspace_confinement_test.go`: `TestWorkspaceSymlinkConfinement`
  - `internal/context/builder_test.go`: `TestContextBuilderEnumeratesCriteriaAndEvidenceInstructions`, `TestContextBuilderConversationSessionHistoryAndToolPairBoundaries`
  - `internal/runtime/runtime_test.go`: `TestCompletionEvidenceGateModesCriteriaStaleHashAndRetries` (including `symlink_escape_rejected_during_completion_revalidation`, plus updated `TestM1GoalToVerifiedArtifactE2E` to pass exact `criterion`)
  - `internal/runtime/subtask_test.go`, `internal/runtime/scheduler_test.go`, `internal/runtime/m3_runtime_test.go`: Updated existing mock fixtures to satisfy strict execution mode / exact `criterion` or explicit `conversation` mode where appropriate without weakening gates.
  - `internal/api/api_test.go` & `internal/api/m4_api_test.go`: Added `TestAPITaskModeValidationAndConversationCompletion` and `TestAPIArtifactContentRejectsSymlinkEscape`; updated fixtures to exercise exact criterion binding and non-`command_log` verification.
  - `internal/telegram/service_test.go`: Added `TestTelegramPlainTextConversationVsSlashTaskExecutionMode` and mode assertions in `TestTelegramLongPollingAuthOwnershipAndIdempotency`; updated approval execution fixture to verify a workspace artifact after `exec_cmd`.

### Benchmark Execution Requirements & Remaining Security Limitations
- **Benchmark execution requirements**: Copy the CI-built `new-agent-linux-arm64` binary to the target Linux ARM64 host (e.g., Raspberry Pi 5 2GB) with `python3` and `/proc` available, `chmod +x new-agent-linux-arm64 deploy/scripts/benchmark-pi5.sh`, and run `./deploy/scripts/benchmark-pi5.sh --binary ./new-agent-linux-arm64 --tasks 10 --concurrency 2 --output bench-synthetic.json` (no API key needed for `--workload synthetic`; `--workload live` additionally requires `--provider-url`, `--model`, and `NEW_AGENT_API_KEY` in the environment).
- **Remaining security limitations**:
  - `os.Root` confines individual open/create/mkdir/stat/walk operations (`openat2` `RESOLVE_BENEATH` on Linux) and `os.SameFile` verifies open-file identity inside `file_read`/`file_write`/`verify_file`, reducing symlink-escape TOCTOU, but because SQLite artifact records store path strings rather than persistent file descriptors/inodes across restarts, concurrent replacement of an *in-workspace* file with another in-workspace file of identical content or across process boundaries remains bounded by rooted path + SHA-256 rather than kernel inode pinning across restarts.
  - `os.Root` rejects absolute symlinks (starting with `/`) even when their target resolves inside the workspace; relative in-workspace symlinks are supported.
  - `exec_cmd` is not an OS/container sandbox and remains governed by the M4 tool review/approval gate.
  - Browser subresource SSRF / DNS rebinding hardening and live external targets remain unverified.

## Exact Files Changed in Telegram Integration Slice (2026-12-10; Remote CI Passed, Live Bot Test Pending)

### Added
- `internal/telegram/service.go`: Private-chat long-polling `Service` using `github.com/go-telegram/bot v1.31.1` (`WithSkipGetMe`, `WithAllowedUpdates({"message"})`, `WithWorkers(1)`, `WithNotAsyncHandlers`, redirect-disabled HTTP client), fail-closed config/allowlist validation, token/secret log redaction (`SanitizeLogText`), UTF-16 bounded plain-text formatter (`BoundTelegramText`), command parser (`ParseMessageInput`), per-chat session isolation (`telegram:<chat_id>`) & update idempotency (`telegram:<chat_id>:update:<update_id>`), strict task & approval ownership checks, Store event subscription routing `tool.approval.requested` and terminal top-level `task.updated` events only to the owning allowlisted chat, and retry/backoff on outbound sends.
- `internal/telegram/service_test.go`: Fake-transport `httptest.Server` & unit tests (code only; **remote CI passed; NOT executed locally**): `TestServiceDisabledWhenUnconfiguredOrInvalid`, `TestParseHelpersBoundingAndTokenSanitization`, `TestTelegramLongPollingAuthOwnershipAndIdempotency`, `TestTelegramApprovalNotificationRoutingBindingAndExecution`, and `TestTelegramRejectApprovalAndSendRetryBackoff`.

### Edited
- `cmd/new-agent/main.go`: Wired `telegram.NewService` into startup and graceful `defer tgSvc.Stop()` shutdown before `rt.Stop()` and `st.Close()`; remains cleanly disabled and non-blocking when unconfigured, logging non-secret status/config errors only.
- `deploy/systemd/new-agent.env.example`, `deploy/openrc/new-agent.confd`, `docs/deployment.md`, `docs/checkpoint.md`: Documented Telegram env vars, strict private-chat allowlist, long-polling behavior, commands, approval routing, remote CI success, and pending live-bot verification.

## Exact Files Changed in M4 Slice (2026-12-10; Decisions Migration CI Verified on Run 48464647388)

### Added
- `internal/review/review.go`: Fixed-endpoint OpenAI Decisions API reviewer (`https://api.openai.com/v1/decisions`, model `gpt-6-luna` default & `NormalizeModel` fail-closed validation) with redirect rejection (`http.ErrUseLastResponse`), `16 Ki` rune fail-closed args limit (`ErrArgsTooLarge`), 6-level `risk` score (`0..5` -> `score * 20`) + 6-choice `risk_category` parsing with strict validation and deterministic reason, untrusted-data framing, secret redaction (`RedactSecrets`, `FormatSafeTaskTitle`), schema-agnostic complete redacted preview (`FormatSafeArgsSummary` with `16 Ki` rune cap + truncation flag), mode validation (`NormalizeMode`), and test-only endpoint helper (`NewOpenAIReviewerForTest`).
- `internal/store/approvals.go`: SQLite CRUD and atomic state transitions for `tool_approvals` (`CreateToolApproval`, `GetToolApproval`, `ListToolApprovals`, `DecideToolApproval`, `ExpireToolApproval`, `CancelToolApproval`, `ConsumeToolApproval` with strict `(id, task_id, action_id, tool_name, args_sha256)` binding, single-use consumption, exact `now >= expires_at` expiry check, plus `cancelPendingApprovalsOnStartupTx`).
- `internal/tools/approval.go`: `ApprovalService` interface and `StoreApprovalService` coordinating persisted approvals, 5-minute default-deny timer, request-context cancellation, immediate wake-on-decision, and atomic single-use consumption.
- `internal/api/m4_handlers.go`: Authenticated HTTP handlers for `GET /api/approvals`, `GET /api/approvals/{id}`, `POST /api/approvals/{id}/approve`, and `POST /api/approvals/{id}/reject`.
- Tests (code only; NOT executed locally): `internal/review/review_test.go`, `internal/tools/m4_review_test.go`, `internal/api/m4_api_test.go`.

### Edited
- `internal/config/config.go` & `internal/config/config_test.go`: Defaulted both `NEW_AGENT_MODEL` (task/orchestrator model, preserving explicit env override) and `NEW_AGENT_REVIEW_MODEL` (Decisions API reviewer) to `gpt-6-luna`; added `ToolReviewMode` (`NEW_AGENT_TOOL_REVIEW_MODE`, default `review`) and `ReviewAPIKey` (`NEW_AGENT_REVIEW_API_KEY`, fallback `OPENAI_API_KEY`).
- `internal/domain/models.go`: Added `ToolApprovalStatus`, `ToolApproval`, and non-secret `ToolReviewStatus`.
- `internal/store/migrations.go`: Added migration v5 (`m4_tool_approvals`).
- `internal/store/store.go`: Added `ErrApprovalExpired`, `FindBlockingInvocation`, `RecordBlockedInvocation`, and startup cancellation of stale pending/unconsumed approvals inside `ReconcileOnStartup`.
- `internal/tools/tools.go`: Added `TaskTitle`, `TaskGoal`, `TaskConstraints` to `ToolContext`; enforced central M4 review & approval gate inside `Runner.Run` for `exec_cmd` and `browser_interact` after `ActionID` idempotency check and before side effects; failed closed on `> 16 Ki` rune args or truncated approval previews; redacted `TaskTitle` before storing/broadcasting approvals; stored only redacted SHA-256 stub in `tool_invocations.args_json` on blocked calls; emitted redacted `tool.review` audit events.
- `internal/runtime/runtime.go`: Wired default `OpenAIReviewer` and `StoreApprovalService` into `tools.Runner`, passed task title/goal/constraints into `ToolContext`, and exposed public non-secret `ToolReviewStatus` and approval management/test helpers.
- `cmd/new-agent/main.go`: Logged non-secret tool review mode status and warning when `full_access` bypass is active.
- `internal/api/server.go`: Registered `/api/approvals*` authenticated routes, extended `GET /api/snapshot` with `pending_approvals` and non-secret `tool_review`, extended `GET /api/tasks/{id}` with `approvals`, and mapped `store.ErrApprovalExpired` to HTTP 409 `approval_expired`.
- `internal/browser/browser_test.go`: Injected low-risk test reviewer in `TestBrowserRealHeadlessNavigateClickScreenshot` so CI headless Chrome verification exercises the gate without live OpenAI credentials.
- `web/src/types.ts`, `web/src/api.ts`, `web/src/App.tsx`, `web/src/styles.css`: Added pending approval banner with 5-minute countdown and Approve Once / Reject controls, SSE listeners for `tool.review` and `tool.approval.*`, task inspector approval history, and read-only Tool Review status/disclosure card in Settings.
- `deploy/systemd/new-agent.env.example`, `deploy/openrc/new-agent.confd`, `docs/deployment.md`: Documented M4 env vars, fixed OpenAI endpoint, `<=60` vs `>60` threshold, 5-minute default-deny approval flow, dangerous `full_access` bypass warning, OpenAI data-disclosure notice, and non-sandbox/estimate disclaimer.

## M4 Tests Added (Passed in GitHub Actions Run 48464647388; Prior Baseline Passed Run 48457177082; Not Executed Locally)

- `internal/config`:
  - `TestLoadModelDefaultsAndOverrides` (verifies both `NEW_AGENT_MODEL` and `NEW_AGENT_REVIEW_MODEL` default to `gpt-6-luna`, explicit overrides work, `ToolReviewMode` defaults to `review`, and `ReviewAPIKey` does not fall back to `NEW_AGENT_API_KEY`)
- `internal/review`:
  - `TestOpenAIReviewerDecisionsRequestSchemaRedactionAndModelDefault` (fixed `/v1/decisions` endpoint, default `gpt-6-luna`, only `model`/`input`/`questions` sent, 6-level `risk` score + 6-choice `risk_category`, untrusted data framing, secret redaction)
  - `TestOpenAIReviewerFractionalScoreMappingAndBoundaries` (`score * 20` mapping across `0`, `1.75`, exact `3.0` -> `60` auto-allow, `3.001` -> `60.02` requires approval, `3.5`, `5.0`, with expected-value score `probabilities` split across `floor(x)`/`ceil(x)`; empty `probabilities` arrays, reversed answer order, unknown fields, and optional root `status` absent/`null`/`completed` accepted; official `usage` fixture with `input_tokens`/`input_tokens_details`/`output_tokens`/`output_tokens_details`/`total_tokens`)
  - `TestOpenAIReviewerFailClosedCases` (missing key, unsupported model `gpt-6.0-luna`/`gpt-4o-mini`/`gpt-5`, non-2xx upstream errors 401/500, missing/wrong root `model`, optional root `status` rejected for `in_progress`/`incomplete`/empty/wrong JSON type, refusal by answer type `type="refusal"`, missing/incomplete/duplicate/unknown answers, wrong answer type, out-of-range score `-0.01`/`5.01`, invalid choice, missing/invalid `confidence`, missing/null/malformed `probabilities`, malformed JSON, no upstream secret leak)
  - `TestOpenAIReviewerTimeoutAndCanceledContext`
  - `TestNormalizeModeModelAndSecretsRedaction`
  - `TestOpenAIReviewerRejectsRedirectsWithoutReachingTarget` (proves 3xx fails closed and redirect target is never reached)
  - `TestOpenAIReviewerOversizedArgsFailClosed` (`> 16 Ki` runes fails closed with `ErrArgsTooLarge` before calling OpenAI)
  - `TestFormatSafeArgsSummaryCompletenessRedactionAndTruncation` (all `browser_interact` and `exec_cmd` fields including typed text and extra keys, redaction, `> 16 Ki` rune truncation warning, and `FormatSafeTaskTitle`)
- `internal/tools`:
  - `TestM4Threshold60AutoAllowsAndPassesTaskContext` (score `60` auto-allow for both `exec_cmd` and `browser_interact`, task context delivery, `ActionID` idempotency on replay)
  - `TestM4UnaffectedToolProceedsWithoutReview` (`file_write` proceeds without reviewer)
  - `TestM4Score61AsksUserAndApproveExecutesOnceWithoutSecondReview` (exact boundary `61`, single-use approve, no second model review, replay approve/consume rejected)
  - `TestM4Score61RejectTimeoutAndCancelNeverExecute` (reject, timeout default deny, exact `now == expires_at` 5-minute equality check on both decide and consume, context cancel)
  - `TestM4OperationBindingNoMutatedArgsAndStartupReconcileCancelsStaleApprovals` (mutated args / wrong actionID / wrong taskID / wrong toolName rejected; `ReconcileOnStartup` cancels stale pending & unconsumed approved rows)
  - `TestM4FailClosedOnReviewerErrorAndExplicitFullAccessBypass` (missing reviewer, API error, invalid score, invalid mode fail closed; explicit `full_access` skips review & approval)
  - `TestM4OversizedArgsAndTruncatedApprovalPreviewFailClosed` (`> 16 Ki` rune raw args and `> 16 Ki` rune expanded approval preview fail closed without auto-allow or pending approval)
  - `TestM4BlockedCallOmitsRawSecretsAndRedactsApprovalTaskTitle` (blocked calls omit raw args/secrets from `tool_invocations` and events while retaining `args_sha256`; approval `TaskTitle` and `ArgsSummary` redact secrets)
  - `TestM4DecisionsFractionalScoreBoundary` (`score == 3.0` auto-allows; `score == 3.01` requires approval with displayed score > 60; out-of-range `5.1` fails closed)
- `internal/api`:
  - `TestAPIToolApprovalFlowSecretRedactionAndReplayProtection` (auth check, snapshot non-secret `tool_review`, pending approval -> approve -> execution -> completion -> 409 replay -> `tool.review` audit event redaction)
  - `TestAPIToolApprovalRejectEndpoint` (authenticated reject flow marks invocation failed and approval rejected; blocked raw command secret absent from `/api/tasks/{id}`, `/api/approvals`, and `tool.*` events; approval `task_title` redacted)

## Exact Files Changed in M3 Slice (2026-12-10)

### Edited
- `go.mod` / `go.sum`: Pinned `github.com/modelcontextprotocol/go-sdk v1.8.0` (official MCP Go SDK supporting MCP `2026-07-28`) and `github.com/chromedp/chromedp v0.24.1` (Go CDP without Node/WebDriver); lockfiles are synced from the successful GitHub Actions `go mod tidy` artifact, with local compilation/testing still prohibited.
- `internal/config/config.go`: Added `MaxMCPServers` (`NEW_AGENT_MAX_MCP_SERVERS`, default `4`) and `ChromePath` (`NEW_AGENT_CHROME_PATH`).
- `internal/domain/models.go`: Added `Active` to `AgentPersona`; added `Memory`, `SkillSummary`, `Skill`, and `MCPServerConfig`.
- `internal/store/migrations.go`: Added migration v4 (`m3_persona_memory_skills_indexes`) adding partial unique index `idx_personas_single_active`, `idx_memories_scope_key`, and `idx_skills_enabled`.
- `internal/store/store.go`: Added `RecordEvent` for transactional post-commit event emission & broadcast.
- `internal/tools/tools.go`: Made `Runner` map concurrency-safe (`sync.RWMutex`), added `UnregisterPrefix`, and sorted `Definitions()` deterministically.
- `internal/context/builder.go`: Injected active persona (explicitly framed as tone/style only — never tool permissions), bounded relevant memories (max 5, <=1500 runes, matching task goal/title & global/session scope), and progressive skill metadata ONLY (`name` + `description`; never preloading `body_markdown`; low-trust framing).
- `internal/runtime/runtime.go`: Integrated `mcpclient.Manager`, registered `load_skill`, `memory_search`, `memory_save`, and SSRF-guarded `browser_interact` tools, synced `SkillsDir` and enabled configured MCP servers on `Start`, and closed MCP subprocesses on `Stop`.
- `internal/api/server.go`: Registered authenticated Persona, Memory, Skills, and MCP server routes; extended `GET /api/snapshot` with `active_persona`, `personas`, `memories`, `skills`, and `mcp_servers`.
- `web/src/types.ts`, `web/src/api.ts`, `web/src/App.tsx`, `web/src/styles.css`: Added responsive Persona, Memories, and Skills views, active persona badge, M3 SSE event listeners, and inline image preview for screenshot artifacts while preserving desktop/mobile SSE and M1/M2 views.
- `.github/workflows/ci.yml`: Added `go mod tidy` step for pinned M3 modules, dedicated headless Chrome preparation step on GitHub runner, `TestBrowserRealHeadlessNavigateClickScreenshot` execution against local `httptest`, and ARM64 build of `./cmd/mcp-fixture`.

### Added
- `internal/store/personas.go`: Persona CRUD, transactional active uniqueness, field/total rune length validation, JSON export/import.
- `internal/store/memories.go`: SQLite Memory CRUD, bounded listing, bounded Chinese/UTF-8 substring & tokenized search, transactional versioned correction (`superseded_by`), soft deletion (`deleted = 1`).
- `internal/store/skills.go`: Progressive `ListSkillSummaries` (excludes `body_markdown`), full `GetSkill`, CRUD, version increment + `previous_body` retention, `RecordSkillFailure` with auto-disable threshold, `RollbackSkill`, and `SyncSkillsFromDir` (`SKILL.md` YAML frontmatter).
- `internal/mcp/client.go`: Official Go SDK stdio MCP `Manager` (`mcp.NewClient` + `mcp.CommandTransport`), process cap, timeout/cancel enforcement, UTF-8 byte output cap, structured `*MCPError`, artifact & `mcp.tool_called` event recording, and `tools.Tool` adapter.
- `internal/mcp/fixture.go` & `cmd/mcp-fixture/main.go`: Deterministic local stdio MCP fixture server (`echo_note`, `math_add`, `fail_demo`, `slow_sleep`) for automated protocol testing only.
- `internal/browser/ssrf.go` & `internal/browser/browser.go`: Strict SSRF validator (blocks `file://`, `javascript:`, `data:`, `chrome://`, localhost, loopback, RFC1918, CGNAT, link-local/cloud metadata, and DNS-resolved private IPs; test-only `WithTestAllowedOrigin` programmatic option with zero production bypass) + `chromedp` `browser_interact` tool (timeout, byte & concurrency caps, Navigate/Type/Click/Read + verified PNG screenshot artifact).
- `internal/runtime/m3_tools.go`: Built-in `load_skill`, `memory_search`, `memory_save` tools and MCP server config/connection lifecycle helpers.
- `internal/api/m3_handlers.go`: HTTP handlers for Personas, Memories, Skills, and MCP server endpoints.
- `web/src/PersonaPanel.tsx`, `web/src/MemoriesPanel.tsx`, `web/src/SkillsPanel.tsx`: Responsive UI panels for Persona (including JSON import/export), Memories (Chinese search, correct, delete), and Skills (progressive catalog, on-demand load/edit, enable/disable, rollback, dir sync).
- Tests (unexecuted locally): `internal/store/m3_store_test.go`, `internal/context/builder_test.go`, `internal/mcp/client_test.go`, `internal/browser/browser_test.go`, `internal/runtime/m3_runtime_test.go`, `internal/api/m3_api_test.go`.
- Deployment docs & examples (untested on live hardware): `docs/deployment.md`, `deploy/openrc/new-agent.initd`, `deploy/openrc/new-agent.confd`, `deploy/systemd/new-agent.service`, `deploy/systemd/new-agent.env.example`, `deploy/logrotate/new-agent`, `deploy/scripts/backup-restore.sh` (with `--dry-run`).

## M3 Tests Added (Passed in GitHub Actions run 48450744822; Not Executed Locally)

- `internal/store`:
  - `TestPersonaCRUDActiveUniquenessValidationAndImportExport`
  - `TestMemoryCRUDChineseSearchCorrectionDeletionAndBounds`
  - `TestSkillsProgressiveMetadataVersioningFailureRollbackAndDirSync`
- `internal/context`:
  - `TestContextBuilderPersonaMemoryBoundsAndProgressiveSkills`
- `internal/mcp`:
  - `TestMCPClientStdioLifecycleListAndCall` (against local deterministic MCP fixture via `TestMain` stdio subprocess)
- `internal/browser`:
  - `TestBrowserSSRFValidation` (pure unit test, runs unconditionally)
  - `TestBrowserRealHeadlessNavigateClickScreenshot` (gated by `NEW_AGENT_RUN_BROWSER_TEST=1`; runs real headless Chrome in GitHub Actions against local `httptest` server)
- `internal/runtime`:
  - `TestMCPAndProgressiveSkillRuntimeToolLoop` (progressive `load_skill` + real stdio MCP fixture `mcp__fixture__echo_note` in provider tool loop)
- `internal/api`:
  - `TestAPIPersonasMemoriesSkillsLifecycle`

## Verification Performed (Static Only; No Local Compile/Test/Browser)

- **Reason not executed locally**: Mandatory user override forbids all local `go`, `npm`, `tsc`, `vite`, `make`, and Chromium/chromedp executions on this 2 GB Alpine host.
- **Static checks performed**:
  - Verified shell syntax (`sh -n`) of `deploy/scripts/backup-restore.sh` and `deploy/openrc/new-agent.initd`.
  - Cross-checked all 46 backend `/api/*` routes in `internal/api/server.go` against all 30 frontend API calls in `web/src/api.ts`.
  - Audited all Go imports across all packages and all TypeScript imports across `web/src/*.ts*` (zero unused imports).
  - Verified SQL column/Scan/INSERT counts for `personas` (11 cols), `memories` (11 cols), `skills` summary (7 cols) & full (9 cols), and partial unique index syntax in migration v4.

## Remote GitHub Actions CI Results

1. `web-build`: `npm run typecheck` (`tsc --noEmit`) and `npm run build` (`vite build`) passed.
2. `go-test-and-build` passed on run `48450744822`; the later lockfile-export workflow (run `48451193156`) also passed:
   - `go mod tidy` resolving pinned `github.com/modelcontextprotocol/go-sdk v1.8.0` and `github.com/chromedp/chromedp v0.24.1`
   - `go vet ./...`
   - `go test -v -race ./...` (all M1 + M2 + M3 unit/store/context/API/runtime/MCP fixture tests)
   - Headless Chrome setup + `NEW_AGENT_RUN_BROWSER_TEST=1 go test -v -race -run TestBrowserRealHeadlessNavigateClickScreenshot ./internal/browser`
   - Linux ARM64 cross-builds (`dist/new-agent-linux-arm64` and `dist/mcp-fixture-linux-arm64`).

## M4 Remote GitHub Actions CI Results

- **Latest M4 Decisions API migration run**: Exact commit `172929f59475bdf63381be897ef8a4e0da102639` (parent `091dd884223bd271d0c1f8ff05a7b33ab18aa126`); GitHub Actions run `48464647388` completed with conclusion `success`.
  - `Web Typecheck & Vite Build`: `npm` typecheck and Vite build passed.
  - `Go Test & ARM64 Build`: `go mod tidy`, `go vet ./...`, `go test -race ./...`, headless Chrome test against local `httptest`, Linux ARM64 binaries (`new-agent` and `mcp-fixture`), and artifact upload all passed.
- **Prior M4 baseline run**: Exact head commit `1e20c01de2227a0fdf16c0ce34da4657ca639a70`; run `48457177082` completed with conclusion `success` (`web-build` and `Go Test & ARM64 Build`).
- These are GitHub-hosted CI results only. No compile, build, test, typecheck, or browser was run locally per user override. CI uses fake HTTP test servers and does **not** validate real OpenAI credentials or live OpenAI Decisions API requests.

## Telegram Remote GitHub Actions CI Results

- Feature commit `ac1d4c72cd70f12b6423a4bf2d2ab72e766c6908`: run `48473999655` passed exact-head web typecheck/build, `go mod tidy`, `go vet ./...`, `go test -race ./...`, headless Chrome test against local `httptest`, Linux ARM64 builds, and artifact uploads.
- CI-generated `go.sum` was downloaded from the `go-module-lockfiles` artifact and committed exactly as `44d08f8c57c6f89781091e45f57e53c9a709504a`; exact-head follow-up run `48474227150` passed the same jobs.
- These are GitHub-hosted CI results only. No local compile/test was performed and no real Telegram Bot API credentials or live chat interaction were used. GitHub emitted a Node.js 20 deprecation warning for current Actions versions; jobs succeeded.

## Agent Runtime Reliability Remote GitHub Actions CI Results

- Exact commit `4ca77f17a9595d6812bf834bac55dcbbad6e4cb8` (parent `b3c402f20ca44ec42a15d54121f7d67eab0a174d`); GitHub Actions run `48528685624` completed with `success`, and its `headSha` matched the commit.
- `Web Typecheck & Vite Build`: frontend typecheck and Vite build passed.
- `Go Test & ARM64 Build`: benchmark harness `sh -n`, AST parsing of both embedded Python blocks, and `--dry-run` check passed; `go mod tidy`, `go vet ./...`, `go test -race ./...`, headless Chrome test against local `httptest`, and Linux ARM64 binary builds passed.
- Downloaded the CI-generated `go-module-lockfiles` artifact and compared `go.mod` / `go.sum` with the checked-in versions; there were no differences.
- These are GitHub-hosted checks only. No local compile/build/test/typecheck/browser execution occurred; no live provider/Telegram call or physical Pi 5 runtime/benchmark was validated. GitHub reported an Actions Node.js 20 deprecation warning; jobs succeeded.

## Explicit Unverified / Blocked Real-Target Items (V1 NOT Complete)

1. **Live LLM Provider**: No real `OPENAI_API_KEY` / `NEW_AGENT_API_KEY` has been configured or validated against a live model-provider endpoint; CI uses deterministic mock/fixture providers.
2. **Live OpenAI Decisions API Reviewer Integration**: The M4 reviewer migration to `POST https://api.openai.com/v1/decisions` (`gpt-6-luna`)—with score `levels` (`label`/`description`) and choice `choices` (`value`/`description`) aligned to OpenAI's official Decisions docs—passed fixture-backed remote CI on commit `172929f59475bdf63381be897ef8a4e0da102639` (Actions run `48464647388`) against fake HTTP test servers only. No real `NEW_AGENT_REVIEW_API_KEY` / `OPENAI_API_KEY` has been configured and no live Decisions API request has been validated.
3. **Real User MCP Servers**: Real user MCP servers are **not authorized or configured**. `internal/mcp/fixture.go` (`cmd/mcp-fixture`) is strictly a deterministic local protocol test fixture, **not** a third-party production integration.
4. **Real External Browser Targets**: CI validates real headless Chrome only against a local `httptest` interactive page via test-only origin injection; live external public websites have not been tested.
5. **Real Hardware & Service Deployment**: Alpine OpenRC (`deploy/openrc/*`), Debian ARM64 systemd (`deploy/systemd/*`), logrotate, WAL backup/restore (`deploy/scripts/backup-restore.sh`), Raspberry Pi 5 runtime execution, and the new ARM64 memory/latency benchmark harness has passed CI syntax/dry-run checks but has **not** been executed on physical hardware.
6. **Browser network boundary**: Current SSRF checks validate the initial and final page URLs, but do not enforce a network-level policy for all subresource requests and DNS rebinding between validation and Chromium resolution. Do not treat this as a hardened browser sandbox for untrusted production browsing; add and CI-verify an egress-filtering proxy/isolation boundary before enabling that use.
7. **Telegram Private-Chat Integration (Live Bot Test Pending)**: Implemented in `internal/telegram/` and wired into `cmd/new-agent/main.go` using `github.com/go-telegram/bot v1.31.1`; exact-head Actions runs `48473999655` and `48474227150` passed, including `go vet`, race tests, and ARM64 build. **No local compile/test and no real BotFather token or live Telegram chat interaction have been used.** Telegram is not yet active on a deployment until `NEW_AGENT_TELEGRAM_BOT_TOKEN` and the private-chat ID allowlist are configured there.

## Current P0 Review and Remote CI Results (2026-12-10)

- Starting checkpoint: private repository `main` at `a81fe750a281364617d157af946cf74d1f18b74f`.
- Review fixes: (1) `exec_cmd` output-limit termination race before `cmd.Start()` published its process handle; (2) fail-closed content verification for oversized re-opened files; (3) Chinese `report.txt 必须包含 PASS` criterion parsing; (4) `test_result` evidence bound to the immutable server-side rule and exact executed command; and (5) provider tool-call argument/batch and Runner input bounds before persistence. Regression tests cover these cases.
- Initial P0 commit `32bff551927a97f0d16467e0f4f6f418063e519c` / Actions run `48557025472` failed one runtime regression: re-opened `file_sha256` acceptance rules were hashed but not re-evaluated against the expected digest. This was fixed in `3a132b583009fa90e96f15d3a1f616964a03b2f1`.
- Exact-head Actions run `48557612919` for `3a132b583009fa90e96f15d3a1f616964a03b2f1` completed successfully. Web typecheck, frontend task-mode tests and Vite build passed. Go job passed deploy/Python syntax and dry-run checks, `go mod tidy` (CI artifact `go.mod`/`go.sum` matched the committed files), `go vet ./...`, `go test -race ./...`, headless Chrome against local `httptest`, Linux ARM64 and runner-host builds, local-mock process E2E, and the 20-task synthetic benchmark. The failed initial run is superseded by this passing exact-head run.
- `gofmt` was run locally; no Go build/test/vet, npm/typecheck, browser run, or benchmark ran locally per the 2 GB Pi constraint. CI used local/mock fixtures, not live OpenAI or Telegram services; no physical Raspberry Pi validation occurred. GitHub emitted an Actions Node.js 20 deprecation warning; jobs succeeded.

## Next Step

1. Configure the Telegram bot token and allowlisted private chat ID securely on the deployment host, then perform a live private-chat smoke test; no bot token was supplied/configured for this CI-only implementation.
2. Validate live OpenAI Decisions API reviewer integration (`NEW_AGENT_REVIEW_API_KEY` + `gpt-6-luna`) and the live LLM provider once authorized credentials are available.
3. Harden the browser's actual outbound network path against subresource SSRF and DNS rebinding, with tests in GitHub Actions only.
4. Validate Raspberry Pi 5 / Debian ARM64 service deployment, backup/restore, and resource/performance baselines on real target hardware. V1 remains incomplete.
