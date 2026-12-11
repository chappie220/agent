# Deployment, Operations, Backup & Upgrade Guide (`new-agent`)

> **Verification Status (Important):** All service definitions, logrotate rules, and backup/restore scripts in `deploy/` are **untested on real Raspberry Pi 5, Alpine OpenRC, and Debian ARM64 hardware**. No system services were installed, enabled, or modified on the development host. Always review and test with `--dry-run` on a staging host first.

## 1. Binary & Runtime Layout

GitHub Actions (`.github/workflows/ci.yml`) builds a static `CGO_ENABLED=0` Linux ARM64 binary (`dist/new-agent-linux-arm64`) with the Vite frontend embedded via `go:embed`.

Recommended filesystem layout:
- Binary: `/usr/local/bin/new-agent` (`0755`)
- Environment secrets: `/etc/new-agent/new-agent.env` (regular non-symlink file, mode `0600`, owned by `root:root`; OpenRC `start_pre()` validates root ownership, non-symlink file/parent, and `0600` before sourcing as root and dropping privileges to `newagent:newagent`)
- Persistent data: `/var/lib/new-agent/data/` (`agent.db`, `agent.db-wal`, `agent.db-shm`, `artifacts/`, `skills/`)
- Agent workspace: `/var/lib/new-agent/workspace/`
- Logs (OpenRC): `/var/log/new-agent/new-agent.log` (systemd uses journald)

## 2. Alpine Linux (OpenRC) Example

Files:
- `deploy/openrc/new-agent.initd` -> copy to `/etc/init.d/new-agent` (`chmod 0755`)
- `deploy/openrc/new-agent.confd` -> copy to `/etc/conf.d/new-agent` (`chmod 0644`)
- `deploy/systemd/new-agent.env.example` -> copy to `/etc/new-agent/new-agent.env` (`chmod 0600`)
- `deploy/logrotate/new-agent` -> copy to `/etc/logrotate.d/new-agent`

Typical operator commands (do not run until staging review is complete):
```sh
addgroup -S newagent
adduser -S -D -H -G newagent newagent
install -d -o newagent -g newagent -m 0750 /var/lib/new-agent/data /var/lib/new-agent/workspace /var/log/new-agent
rc-update add new-agent default
rc-service new-agent start
rc-service new-agent status
```

## 3. Debian ARM64 (`systemd`) Example

Files:
- `deploy/systemd/new-agent.service` -> copy to `/etc/systemd/system/new-agent.service`
- `deploy/systemd/new-agent.env.example` -> copy to `/etc/new-agent/new-agent.env` (`chmod 0600`)

Typical operator commands (untested on live Debian ARM64):
```sh
sudo useradd --system --home-dir /var/lib/new-agent --shell /usr/sbin/nologin newagent
sudo install -d -o newagent -g newagent -m 0750 /var/lib/new-agent/data /var/lib/new-agent/workspace
sudo systemctl daemon-reload
sudo systemctl enable --now new-agent
sudo systemctl status new-agent
sudo journalctl -u new-agent -f
```

## 4. Health Checks & Log Rotation

- **Health endpoint:** `GET http://127.0.0.1:8080/api/health` (unauthenticated, returns `{"ok":true,"app_name":"new-agent"}`).
  ```sh
  curl -fsS http://127.0.0.1:8080/api/health
  ```
- **Reverse proxy (TLS / LAN access):** Bind `NEW_AGENT_ADDR=127.0.0.1:8080` and terminate TLS in Caddy/Nginx/Tailscale. Keep `proxy_buffering off;` (SSE already sends `X-Accel-Buffering: no`) so `/api/events` streams cleanly.
- **Log rotation:**
  - Alpine OpenRC: install `deploy/logrotate/new-agent` (`daily`, `rotate 14`, `copytruncate`, `compress`).
  - Debian systemd: configure `SystemMaxUse=100M` in `/etc/systemd/journald.conf`.

## 5. WAL-Aware Backup & Restore

Run restore and recovery with the same administrator account, script, and destination paths. The scripts share a versioned, checksummed journal. Root stores it under `/var/lib/new-agent-restore`. A non-root administrator uses `$HOME/.new-agent-restore`. An explicit `NEW_AGENT_RESTORE_CONTROL_DIR` must be an administrator-owned private directory under trusted parents. Stage and original files remain under `${DATA_DIR}/.restore-state`. A damaged or mismatched journal requires operator inspection while the maintenance lock remains in place.

`new-agent` runs SQLite in `journal_mode=WAL`. **Never back up a live WAL database with plain `cp`**, because copying `agent.db` without a consistent transaction boundary or matching `-wal` frames can corrupt the backup.

Use `deploy/scripts/backup-restore.sh` (supports `--dry-run`):

```sh
# 1. Preview commands without touching disk:
sh deploy/scripts/backup-restore.sh --dry-run --data-dir /var/lib/new-agent/data --backup-dir /var/backups/new-agent backup

# 2. Take a consistent online WAL-aware snapshot (safe while running):
sh deploy/scripts/backup-restore.sh --data-dir /var/lib/new-agent/data --backup-dir /var/backups/new-agent backup

# 3. Verify checksums and SQLite PRAGMA integrity_check:
sh deploy/scripts/backup-restore.sh verify /var/backups/new-agent/new-agent-<STAMP>

# 4. Restore (STOP the new-agent service first!):
#    rc-service new-agent stop   (Alpine)  OR  sudo systemctl stop new-agent  (Debian)
sh deploy/scripts/backup-restore.sh --dry-run --data-dir /var/lib/new-agent/data restore /var/backups/new-agent/new-agent-<STAMP>
sh deploy/scripts/backup-restore.sh --data-dir /var/lib/new-agent/data restore /var/backups/new-agent/new-agent-<STAMP>
```

## 6. Safe Upgrade & Rollback Procedure

1. Take and verify a WAL-aware backup (`backup-restore.sh backup` + `verify`).
2. Keep a copy of the previous binary: `/usr/local/bin/new-agent.prev`.
3. Stop the service cleanly (`SIGTERM` drains HTTP requests and closes MCP subprocesses cleanly).
4. Atomically replace `/usr/local/bin/new-agent` with the new ARM64 binary (`install -m 0755 ...`).
5. Start the service; SQLite migrations (`schema_migrations`) apply transactionally on startup, and `ReconcileOnStartup` safely handles interrupted runs without re-queuing paused/cancelled tasks.
6. Verify `GET /api/health` and inspect logs.
7. **Rollback:** If the new binary fails health checks, stop the service, restore `/usr/local/bin/new-agent.prev`, and if a new migration was applied, restore the pre-upgrade SQLite snapshot with `backup-restore.sh restore`.

## 7. Security Notes for MCP & Browser Tools

- **MCP servers:** No external MCP servers are configured by default. Only add trusted local stdio servers via `/api/mcp/servers` or settings; process counts, timeouts, and output bytes are strictly capped.
- **Browser tool (`browser_interact`):** Requires a local headless Chromium/Chrome binary (`NEW_AGENT_CHROME_PATH`). Production SSRF validation unconditionally blocks `file://`, `localhost`, loopback, RFC1918 private networks, link-local/cloud metadata (`169.254.169.254`), and DNS rebinding to private IPs.

## 8. Tool Execution Review & Human Approval (`exec_cmd` & `browser_interact`)

By default (`NEW_AGENT_TOOL_REVIEW_MODE=review`), every `exec_cmd` and `browser_interact` invocation passes through a mandatory central review gate inside `tools.Runner.Run` before any side effect occurs. Other tools (`file_read`, `file_write`, `file_search`, `http_fetch`, `verify_file`, `spawn_subtask`, `load_skill`, `memory_*`, and MCP tools) proceed without this review.

### Required Environment Configuration (Review Mode)

Set these in `/etc/new-agent/new-agent.env` (`chmod 0600`):

- `NEW_AGENT_MODEL=gpt-6-luna` (default task/orchestrator model; overridable via env or Web UI Settings)
- Optional `NEW_AGENT_MODEL_PRICING` maps model names to `input_usd_per_million` and `output_usd_per_million`. The ledger labels costs calculated from configured prices as estimated. For example, `{"fixture-model":{"input_usd_per_million":1.5,"output_usd_per_million":6}}`. A turn with missing provider costs and insufficient pricing or token data is recorded as unknown.
- `NEW_AGENT_TOOL_REVIEW_MODE=review` (default when unset)
- `NEW_AGENT_REVIEW_API_KEY=sk-...` (optional fallback: `OPENAI_API_KEY`; never falls back to `NEW_AGENT_API_KEY` or SQLite provider settings)
- `NEW_AGENT_REVIEW_MODEL=gpt-6-luna` (optional; defaults to `gpt-6-luna`, the exact and currently sole model supported by OpenAI Decisions API — any other value fails closed)

The reviewer always calls the fixed official OpenAI Decisions API endpoint `https://api.openai.com/v1/decisions` with Bearer authentication and HTTP redirects disabled (`3xx` fails closed without following). Arbitrary OpenAI-compatible base URLs are intentionally unsupported. The reviewer API key is read from environment only and is never persisted in SQLite, logged, exposed via `/api/snapshot` or UI, or placed inside model input payloads. Decisions API requests are priced on input tokens only with zero output tokens.

### Risk Score Mapping, Threshold & Human Approval Semantics

- Each review sends a single Decisions request containing two questions:
  1. `risk` (`type: "score"`): 6 ordered rubric levels (`0..5`), returning a probability-weighted expected index `score` in `[0, 5]` (may be fractional), mapped to `riskPercent = score * 20` (`0..100`).
  2. `risk_category` (`type: "choice"`): selects one fixed primary risk category from 6 predefined options to construct a deterministic approval/audit reason without free-form text generation.
- **Bounded full visibility (`16 Ki` runes):** Operations whose arguments exceed `16,384` runes (or whose redacted approval preview exceeds `16,384` runes) fail closed (`operation exceeds review input limit` / truncated preview) and never auto-execute or prompt for approval of an incomplete operation.
- **`riskPercent <= 60` (`score <= 3.0`):** Automatically allows the exact proposed `exec_cmd` or `browser_interact` operation to execute unchanged.
- **`riskPercent > 60` (`score > 3.0`):** Creates a persisted pending approval bound to the exact `(task_id, action_id, tool_name, sha256(args_json))` with a complete, secret-redacted preview of all proposed fields (and redacted task title) and notifies authenticated Web UI clients via SSE (`tool.approval.requested`) and `/api/approvals`.
  - The user has **5 minutes** (`now < expires_at`) to approve (`POST /api/approvals/{id}/approve`) or reject (`POST /api/approvals/{id}/reject`).
  - At or after `expires_at`, timeout / no response / task cancellation / server restart defaults to **deny** and never executes.
  - A user approval grants **single-use full access for that exact operation** without a second model review; replay and mutated arguments are rejected.
- **Fail-closed on reviewer errors & minimal blocked storage:** Missing key, unsupported model override, invalid mode, HTTP non-2xx/API error (including `3xx` redirects), network timeout, unexpected root `model`, non-completed response `status` (`in_progress`, `incomplete`, empty, or wrong type — absent/`null`/`completed` accepted), per-question refusal (`answer.type == "refusal"`), missing/invalid `confidence` or `probabilities`, malformed or incomplete answers, invalid choice, out-of-range score, or oversized input always **fail closed** and never execute. Blocked/unexecuted `tool_invocations` records omit raw tool arguments and store only a redacted stub with `args_sha256`.

### Explicit Bypass Mode (`full_access` — Dangerous)

Operators may explicitly opt out of model review and approval prompts by setting:

```sh
NEW_AGENT_TOOL_REVIEW_MODE=full_access
```

> **Warning:** `full_access` is dangerous and disables both OpenAI risk review and human approval prompts for `exec_cmd` and `browser_interact`. When enabled, the server logs a startup warning, displays a warning pill in the Web UI, and records `outcome="bypass"` in `tool.review` audit events. Existing non-review controls (command/browser timeouts, output byte limits, browser SSRF checks, heavy-tool concurrency caps, and `ActionID` idempotency) remain enforced. Never enable `full_access` unless you explicitly accept unreviewed shell and browser execution.

### Data Disclosure & Operational Limitations

- **External Data Disclosure (OpenAI):** In `review` mode, bounded task title/goal/constraints, tool name, and redacted proposed arguments for `exec_cmd` and `browser_interact` are sent to the OpenAI Decisions API (`https://api.openai.com/v1/decisions`). **Do not put secrets, passwords, API keys, or private tokens in shell commands or URLs**—best-effort pattern redaction is applied before sending and logging, but it cannot detect arbitrary secret formats.
- **Not a Security Sandbox or Guarantee:** The `0..100` risk score (`score * 20`) is an **uncalibrated model estimate**, not a calibrated probability, formal security boundary, or guarantee. `exec_cmd` and `browser_interact` still require host/OS/container isolation and network egress controls appropriate for your threat model.
- **Validation Status:** Automated tests validate the OpenAI Decisions API wire format (`model: "gpt-6-luna"`, `input`, `questions`), fractional score mapping (`score * 20`), boundary (`score == 3.0` vs `> 3.0`), approval/reject/expiry/cancel/binding/replay, and bypass behavior against local fake HTTP test servers. **Live OpenAI Decisions API integration with real credentials has not yet been validated.**

## 9. Telegram Private-Chat Integration (Long Polling Only)

`new-agent` includes optional private-chat Telegram integration powered by `github.com/go-telegram/bot v1.31.1` using **outbound long polling only** (`getUpdates` with `allowed_updates=["message"]`). No public webhook endpoint or inbound internet port is opened.

### Enablement & Fail-Closed Configuration

Telegram integration is **disabled by default** and never blocks application startup. It enables only when **both** environment variables are configured in `/etc/new-agent/new-agent.env` (`chmod 0600`) and pass strict validation:

- `NEW_AGENT_TELEGRAM_BOT_TOKEN`: BotFather token (read from environment only; never persisted in SQLite, logged, or echoed in errors/replies).
- `NEW_AGENT_TELEGRAM_ALLOWED_CHAT_IDS`: Strict comma-separated list of positive integer private chat IDs (e.g. `123456789,987654321`). Empty entries, non-digits, zero, or negative group/channel IDs fail closed and keep Telegram disabled.

### Isolation, Commands & Approval Routing

- **Strict private-chat authorization:** Non-private chats (`group`, `supergroup`, `channel`), non-allowlisted chat IDs, and bot-authored messages are silently ignored with no reply.
- **Per-chat session isolation & idempotency:** Each allowlisted chat maps to its own isolated session `telegram:<chat_id>`. Ordinary text messages and `/task <goal>` submit durable tasks via `Runtime.SubmitGoal` with idempotency key `telegram:<chat_id>:update:<update_id>` so duplicate update deliveries do not create duplicate tasks.
- **Supported commands (plain text, bounded to Telegram's 4096 UTF-16 unit limit):**
  - `<text>` or `/task <goal>` — create a durable task in this chat's session
  - `/start`, `/help` — show session info or command help
  - `/tasks` — list recent tasks belonging to this chat
  - `/status <id>` — inspect an owned task's status, usage, artifacts, pending approvals, and latest output
  - `/pause <id>`, `/resume <id> [instruction]`, `/cancel <id>`, `/instruct <id> <text>` — control owned tasks
  - `/approvals`, `/approve <id>`, `/reject <id>` — list and decide pending high-risk tool approvals bound to this chat's session
- **Cross-chat & cross-session ownership checks:** Every task read/control and approval read/decision verifies that the referenced task or approval belongs to `telegram:<chat_id>`.
- **Event notifications:** The Telegram service subscribes to Store events and sends pending approval alerts (with secret-redacted summary and `/approve <id>` / `/reject <id>` syntax) and terminal top-level task completion/failure notices **only** to the owning allowlisted chat, without noisy intermediate updates.

### Validation Status (Remote CI Passed; Live Bot Test Pending)

> **Not Live-Verified:** Telegram integration's fake-transport tests and ARM64 build passed in GitHub Actions runs `48473999655` and `48474227150`; it has **not** been tested with a real Telegram BotFather token or live Telegram Bot API. Do not treat the integration as live or production-verified until an authorized live bot test succeeds.

## 10. Raspberry Pi 5 (2GB ARM64) Resource & Performance Benchmark

Use `deploy/scripts/benchmark-pi5.sh` to measure peak RSS (`VmHWM` / sampled `VmRSS`), wall time, per-task latency (`min`/`p50`/`p95`/`max`), and throughput of a **prebuilt** `new-agent-linux-arm64` binary on a 2GB Raspberry Pi 5 without compiling on the host or requiring live LLM credentials.

> **Synthetic vs. Real Target Distinction:** The default `--workload synthetic` mode runs an isolated local Python OpenAI-compatible SSE mock server and measures local binary startup, HTTP/SSE decoding, SQLite WAL persistence, `file_write` + `verify_file` completion-evidence overhead, and peak memory footprint only. It does **not** measure real external LLM latency, token generation speed, or production network behavior. Physical Raspberry Pi 5 hardware has **not** yet been benchmarked.

### Running on a Raspberry Pi 5 (ARM64)

1. Download the `new-agent-linux-arm64` artifact from a passing GitHub Actions run onto the Pi 5 and mark it executable:
   ```sh
   chmod +x ./new-agent-linux-arm64
   ```
2. Preview the benchmark configuration with `--dry-run`:
   ```sh
   sh deploy/scripts/benchmark-pi5.sh --dry-run --binary ./new-agent-linux-arm64
   ```
3. Run the default synthetic benchmark (no API keys required; executes mixed `conversation` and `execution` tasks with `verify_file` criteria):
   ```sh
   sh deploy/scripts/benchmark-pi5.sh \
     --binary ./new-agent-linux-arm64 \
     --tasks 20 \
     --concurrency 2 \
     --output pi5-synthetic-bench.json
   ```
4. *(Optional, requires explicit authorization and real credentials)* Run against a live OpenAI-compatible provider:
   ```sh
   NEW_AGENT_API_KEY="sk-..." sh deploy/scripts/benchmark-pi5.sh \
     --binary ./new-agent-linux-arm64 \
     --workload live \
     --provider-url https://api.openai.com/v1 \
     --model gpt-6-luna \
     --tasks 4 \
     --concurrency 1 \
     --output pi5-live-bench.json
   ```
