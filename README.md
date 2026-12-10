# new-agent

A lightweight, persistent personal task-execution agent built in Go + React/TypeScript (Vite) + SQLite, designed for low-memory Linux ARM64 hosts such as a **2 GB Raspberry Pi 5** running Alpine Linux (OpenRC) or Debian (systemd).

## Architecture Overview

- **Single Static Binary**: Go backend (`cmd/new-agent`) embeds the built React/Vite SPA (`web/dist`) and persists all state in SQLite WAL mode (`agent.db`) with forward-only schema migrations (`v1`–`v7`).
- **Two Explicit Task Modes**:
  - `conversation` (default in Web UI and Telegram plain text): direct assistant replies with bounded per-session conversation history and preserved tool-call/tool-result boundaries.
  - `execution` (explicit opt-in in Web UI, `/task` in Telegram, default for legacy API callers and cron schedules): persistent workspace task loop that **never completes from prose or exit-0 shell logs alone**.
- **Native OpenAI Responses API & Chat Completions Compatibility**:
  - OpenAI `gpt-6-luna` defaults to the native **Responses API** (`POST /v1/responses`) with configurable `reasoning.effort` (default `medium` for agent tool use), flat tool definitions, typed `function_call`/`function_call_output` items preserving `call_id`, and fail-closed SSE/JSON validation.
  - Explicit **Chat Completions** compatibility (`POST /v1/chat/completions`) for OpenAI-compatible proxies/local models; sends `reasoning_effort: "none"` *only* when explicitly using OpenAI `gpt-6-luna` with tools in Chat Completions and never sends OpenAI-only reasoning parameters to non-OpenAI providers.
- **Security & Reliability Controls**:
  - **Credential Origin Isolation**: API keys in SQLite (`provider_credentials`) are scoped strictly by `(provider_name, normalized_origin)`. Switching Base URL never reuses another origin's key and never sends an OpenAI env key to a custom SQLite proxy origin.
  - **Server-Side Immutable Acceptance Rules**: Execution criteria (`file_exists`, `file_contains`, `file_sha256`, tightly bound `test_result`) are derived server-side at task creation time (`task_acceptance_rules`) and re-verified on disk via `os.Root` + SHA-256 at completion. Unknown rules never auto-pass.
  - **Workspace Symlink Confinement**: `file_read`, `file_write`, `verify_file`, `file_search`, artifact download API, and completion hash revalidation use Go `os.Root` confinement.
  - **Bounded `exec_cmd`**: Hard stdout/stderr/drain/output/error/artifact/DB caps, drained pipes, process-group kill (`Setpgid`) on timeout or over-limit, and minimal allowlisted child environment (no API/proxy/auth secrets).
  - **Hardened `http_fetch`**: HTTP/HTTPS only, IPv4/IPv6 private/loopback/link-local/metadata/CGNAT blocking, redirect re-validation & cap, disabled proxy bypass, and DNS-rebinding defense (validated IP dial with preserved TLS `ServerName`).
  - **Memory Session/Owner Isolation**: `memory_search`, `memory_save`, `memory_delete`, and session-scoped `/api/memories` enforce strict session isolation unless shared global memory is explicitly enabled (`NEW_AGENT_ALLOW_SHARED_GLOBAL_MEMORY=true`).
  - **M4 Tool Review & Approval Gate**: Central fail-closed gate for `exec_cmd` and `browser_interact` using OpenAI Decisions API (`gpt-6-luna`), 5-minute default-deny human approval, and explicit `full_access` opt-in bypass.
  - **Quiet Secret Handling**: Pairing codes, OTPs, and tokens are never printed to normal startup logs; OpenRC enforces mode `0600` on `/etc/new-agent/new-agent.env`.

## Quick Start (Prebuilt ARM64 Release on Alpine Linux)

> **Note:** Do not compile on a 2 GB Raspberry Pi 5; download the prebuilt static `linux/arm64` release bundle from GitHub Releases (or GitHub Actions artifacts).

```sh
# 1. Verify release tarball checksum
sha256sum -c SHA256SUMS

# 2. Extract release bundle
tar -xzf new-agent-vX.Y.Z-linux-arm64.tar.gz
cd new-agent-vX.Y.Z-linux-arm64

# 3. Preview install (dry run, makes no changes)
sh deploy/scripts/install-alpine-arm64.sh --dry-run

# 4. Install binary, OpenRC service, and 0600 env template
doas sh deploy/scripts/install-alpine-arm64.sh

# 5. Configure secrets (mode 0600 enforced by OpenRC) and start
doas chmod 0600 /etc/new-agent/new-agent.env
doas vi /etc/new-agent/new-agent.env
doas rc-service new-agent start
```

### Upgrade, Backup/Restore, and Uninstall

```sh
# Safe upgrade with automatic health-check rollback
doas sh deploy/scripts/upgrade-alpine-arm64.sh --binary ./bin/new-agent-linux-arm64 --checksums ./SHA256SUMS

# Restore from a timestamped backup directory
doas sh deploy/scripts/restore-alpine-arm64.sh --backup-dir /var/backups/new-agent/upgrade-YYYYMMDDTHHMMSSZ

# Uninstall binary & service (RETAINS /var/lib/new-agent and /etc/new-agent by default)
doas sh deploy/scripts/uninstall-alpine-arm64.sh
```

See [docs/deployment.md](docs/deployment.md) (English) and [docs/deployment-zh.md](docs/deployment-zh.md) (中文部署指南) for full operator instructions, systemd examples, Telegram setup, and Raspberry Pi 5 synthetic/live benchmarking (`deploy/scripts/benchmark-pi5.sh`).

## Key Environment Variables

| Variable | Default | Description |
| --- | --- | --- |
| `NEW_AGENT_ADDR` | `127.0.0.1:8080` | Bind address (keep loopback behind TLS reverse proxy) |
| `NEW_AGENT_DATA_DIR` | `./data` | SQLite DB, artifacts, skills, and `pairing.code` (0600 if auto-generated) |
| `NEW_AGENT_WORKSPACE_DIR` | `./workspace` | Confined workspace root for file tools |
| `NEW_AGENT_MAX_TURNS` | `2` | Worker turn concurrency |
| `NEW_AGENT_MAX_HEAVY_TOOLS` | `1` | Heavy tool concurrency (`exec_cmd`, `browser_interact`) |
| `NEW_AGENT_PROVIDER` | `openai-compatible` | `openai` or `openai-compatible` |
| `NEW_AGENT_PROVIDER_PROTOCOL` | `auto` | `auto`, `responses`, or `chat_completions` |
| `NEW_AGENT_BASE_URL` | `https://api.openai.com/v1` | Normalized provider Base URL (strictly http/https, no userinfo) |
| `NEW_AGENT_MODEL` | `gpt-6-luna` | Default task model |
| `NEW_AGENT_REASONING_EFFORT` | `auto` | `none`, `low`, `medium`, `high`, `xhigh`, `max` (OpenAI only) |
| `NEW_AGENT_API_KEY` | *(unset)* | Env API key strictly bound to `NEW_AGENT_BASE_URL` origin |
| `NEW_AGENT_PAIRING_CODE` | *(auto 0600 file)* | Web login pairing code (never printed to startup logs) |
| `NEW_AGENT_TOOL_REVIEW_MODE` | `review` | `review` (fail-closed) or `full_access` (explicit bypass) |
| `NEW_AGENT_ALLOW_SHARED_GLOBAL_MEMORY` | `false` | Opt-in shared read/write access to `global` memory scope |

## Honest Verification Scope

- Automated builds, typechecks, `go vet`, `go test -race ./...`, real-process local-mock E2E checks, and 20-task synthetic benchmarks run in **GitHub Actions CI** (`.github/workflows/ci.yml`).
- **Not verified by CI**: live OpenAI Responses/Decisions API credentials, live Telegram Bot API tokens/chats, public external websites, or physical Raspberry Pi 5 hardware runs.
