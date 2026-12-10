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
