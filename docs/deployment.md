# Deployment, Operations, Backup & Upgrade Guide (`new-agent`)

> **Verification Status (Important):** All service definitions, logrotate rules, and backup/restore scripts in `deploy/` are **untested on real Raspberry Pi 5, Alpine OpenRC, and Debian ARM64 hardware**. No system services were installed, enabled, or modified on the development host. Always review and test with `--dry-run` on a staging host first.

## 1. Binary & Runtime Layout

GitHub Actions (`.github/workflows/ci.yml`) builds a static `CGO_ENABLED=0` Linux ARM64 binary (`dist/new-agent-linux-arm64`) with the Vite frontend embedded via `go:embed`.

Recommended filesystem layout:
- Binary: `/usr/local/bin/new-agent` (`0755`)
- Environment secrets: `/etc/new-agent/new-agent.env` (`0600`, owned by `newagent:newagent`)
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

- `NEW_AGENT_TOOL_REVIEW_MODE=review` (default when unset)
- `NEW_AGENT_REVIEW_API_KEY=sk-...` (optional fallback: `OPENAI_API_KEY`; never falls back to `NEW_AGENT_API_KEY` or SQLite provider settings)
- `NEW_AGENT_REVIEW_MODEL=gpt-4o-mini` (any OpenAI model supporting `/v1/responses` strict JSON schema output)

The reviewer always calls the fixed official OpenAI endpoint `https://api.openai.com/v1/responses` with Bearer authentication, HTTP redirects disabled (`3xx` fails closed without following), `store: false`, and no reviewer tools. Arbitrary OpenAI-compatible base URLs are intentionally unsupported. The reviewer API key is read from environment only and is never persisted in SQLite, logged, exposed via `/api/snapshot` or UI, or placed inside model input payloads.

### Risk Score Threshold & Human Approval Semantics

- The reviewer returns a strict JSON object containing an integer `risk_score` (`0..100`) and a short `reason`.
- **Bounded full visibility (`16 Ki` runes):** Operations whose arguments exceed `16,384` runes (or whose redacted approval preview exceeds `16,384` runes) fail closed (`operation exceeds review input limit` / truncated preview) and never auto-execute or prompt for approval of an incomplete operation.
- **`risk_score <= 60`:** Automatically allows the exact proposed `exec_cmd` or `browser_interact` operation to execute unchanged.
- **`risk_score > 60`:** Creates a persisted pending approval bound to the exact `(task_id, action_id, tool_name, sha256(args_json))` with a complete, secret-redacted preview of all proposed fields (and redacted task title) and notifies authenticated Web UI clients via SSE (`tool.approval.requested`) and `/api/approvals`.
  - The user has **5 minutes** (`now < expires_at`) to approve (`POST /api/approvals/{id}/approve`) or reject (`POST /api/approvals/{id}/reject`).
  - At or after `expires_at`, timeout / no response / task cancellation / server restart defaults to **deny** and never executes.
  - A user approval grants **single-use full access for that exact operation** without a second model review; replay and mutated arguments are rejected.
- **Fail-closed on reviewer errors & minimal blocked storage:** Missing key or model, invalid mode, HTTP/API error (including `3xx` redirects), network timeout, refusal, malformed JSON/schema, out-of-range score, empty reason, or oversized input always **fail closed** and never execute. Blocked/unexecuted `tool_invocations` records omit raw tool arguments and store only a redacted stub with `args_sha256`.

### Explicit Bypass Mode (`full_access` — Dangerous)

Operators may explicitly opt out of model review and approval prompts by setting:

```sh
NEW_AGENT_TOOL_REVIEW_MODE=full_access
```

> **Warning:** `full_access` is dangerous and disables both OpenAI risk review and human approval prompts for `exec_cmd` and `browser_interact`. When enabled, the server logs a startup warning, displays a warning pill in the Web UI, and records `outcome="bypass"` in `tool.review` audit events. Existing non-review controls (command/browser timeouts, output byte limits, browser SSRF checks, heavy-tool concurrency caps, and `ActionID` idempotency) remain enforced. Never enable `full_access` unless you explicitly accept unreviewed shell and browser execution.

### Data Disclosure & Operational Limitations

- **External Data Disclosure (OpenAI):** In `review` mode, bounded task title/goal/constraints, tool name, and redacted proposed arguments for `exec_cmd` and `browser_interact` are sent to OpenAI (`https://api.openai.com/v1/responses`, `store: false`). **Do not put secrets, passwords, API keys, or private tokens in shell commands or URLs**—best-effort pattern redaction is applied before sending and logging, but it cannot detect arbitrary secret formats.
- **Not a Security Sandbox or Guarantee:** The `0..100` risk score is an **uncalibrated model estimate**, not a formal security boundary or probability guarantee. `exec_cmd` and `browser_interact` still require host/OS/container isolation and network egress controls appropriate for your threat model.
- **Validation Status:** Automated tests validate the OpenAI Responses API wire format, schema parsing, threshold (`60` vs `61`), approval/reject/expiry/cancel/binding/replay, and bypass behavior against local fake HTTP test servers. **Live OpenAI API integration with real credentials has not yet been verified.**
