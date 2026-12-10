# Project Checkpoint — new-agent

Updated: 2026-12-10 (M1 fixture-backed CI verification passed; no local build/test)  
Host: Alpine Linux v3.24.4 (`aarch64`, `6.18.64-0-rpi`, 1984 MiB RAM, ~496 MiB exec ceiling)  
Toolchains present on host (not invoked for compilation/tests per user override): `go1.26.11 linux/arm64`, `node v24.22.3`, `npm 11.12.1`, `sqlite3 3.53.4`, `chromium 158.0.8127.36`

## Mandatory User Override & Publishing Constraints

- **DO NOT COMPILE LOCALLY**: Never run `go build`, `go test`, `go vet`, `npm/pnpm/yarn build`, `vite build`, `tsc`, `make`, or any other compilation/build/test command on this host.
- **Remote CI Only (Gated by Authorization)**: Required builds and tests are defined in `.github/workflows/ci.yml` for GitHub Actions. Do **not** initialize/publish a public repository, push code, or dispatch workflows without explicit user authorization.
- **Memory & Process Discipline**: Single serial agent only; no subagents, no Chromium/browser runs, no full-tree dumps, no full clones, bounded outputs only. Existing read-only checkouts under `/root/.gemini/antigravity-cli/brain/2b7146f7-7672-48c6-9999-21b5df197ae8/scratch/refs/{Octopus-SI-OS,openclaw,hermes-agent}` were inspected read-only and never modified.

## Milestone Status

- [x] **M0**: Pinned reference repos (`Octopus-SI-OS@1329389`, `openclaw@92a58b6`, `hermes-agent@d294e7c`) and wrote `docs/reference-audit.md` (re-verified commit SHAs and key sampled paths directly against read-only checkouts on 2026-12-10).
- [x] **M1**: Web goal → persistent task → configurable provider → tool execution → artifact verification → web display (**fixture-backed CI verified; live-provider credential validation remains outstanding**).
  - **Code implemented**: context builder, persistent task runtime + completion verification gate, authenticated HTTP/SSE API + static asset serving, minimal responsive React/TypeScript/Vite web UI, embedded fallback assets, and GitHub Actions CI workflow.
  - **GitHub Actions**: run `48444548900` on commit `4ba4b0b6be96152e6ce7b92b8a3d35b90cb1e2f4` passed on 2026-12-10: frontend typecheck/build, `go vet ./...`, `go test -v -race ./...`, Linux ARM64 build, and artifact upload.
- [ ] **M2**: Multi-step execution, subtasks, unified events, cron schedules, cancel/pause/resume, crash recovery & reconciliation.
- [ ] **M3**: Persona, memory (SQLite + Chinese search), progressive skills, MCP tool call, browser flow, responsive multi-device UI, ARM64 package & deployment/benchmarks.

## Exact Files Changed in This Slice (2026-12-10)

### Edited
- `internal/store/store.go`: Added `ListMessagesByTask` and `ListRuns` read helpers (preserving all existing methods and migrations).
- `docs/checkpoint.md`: Updated with user override, exact file inventory, non-compiling audit record, blockers, and next step.

### Added
- `internal/context/builder.go`: Bounded model input builder assembling active task goal/constraints/acceptance criteria, recorded steps, artifact summaries, and paired tool-call/tool-result history without mutating raw messages.
- `internal/runtime/runtime.go`: Persistent task scheduler/runner with startup reconciliation (`ReconcileOnStartup`), per-session writer serialization, bounded global turn workers (`MaxAgentTurns`), retryable provider backoff, deterministic action IDs for idempotent tool invocations, repeated-failure guard, revision fencing, evidence-based acceptance verification gate, and server-side provider config management (stripping `api_key` from public reads).
- `internal/runtime/runtime_test.go`: Fixture-backed E2E tests (`TestM1GoalToVerifiedArtifactE2E`, `TestCompletionGateBlocksUnverifiedClaim`) using local OpenAI-compatible `httptest.Server` (passed in GitHub Actions run `48444548900`).
- `internal/api/server.go`: Stdlib HTTP/SSE server with rate-limited pairing (`POST /api/auth/pair`), HMAC `HttpOnly` cookie / `Bearer` auth, `GET /api/snapshot`, `GET/POST /api/sessions`, `GET/POST /api/tasks`, `GET /api/tasks/{id}`, `POST /api/tasks/{id}/control`, `GET /api/artifacts/{id}`, `GET /api/artifacts/{id}/content`, `GET/PUT /api/settings/provider`, sequenced `GET /api/events` SSE catchup + live stream, and embedded SPA static serving.
- `internal/api/api_test.go`: End-to-end API test covering 401 enforcement, pairing, idempotent task submission, tool + verified artifact execution, SSE catchup, and provider secret redaction (passed in GitHub Actions run `48444548900`).
- `web/embed.go` & `web/dist/index.html`: Go `//go:embed all:dist` wrapper with placeholder `index.html` so `go test ./...` works even before Vite output is copied into `web/dist`.
- `cmd/new-agent/main.go`: Main daemon entrypoint wiring config, SQLite store, tool runner, runtime, embedded web UI, API server, and graceful SIGINT/SIGTERM shutdown.
- `web/package.json`, `web/tsconfig.json`, `web/vite.config.ts`, `web/index.html`, `web/src/main.tsx`, `web/src/types.ts`, `web/src/api.ts`, `web/src/styles.css`, `web/src/App.tsx`: Minimal responsive React + TypeScript + Vite web UI supporting pairing, goal submission with idempotency keys, live SSE updates, task list/session feed, task inspector (pause/resume/cancel/steer, steps timeline, verified artifact links), and provider settings.
- `.github/workflows/ci.yml`: GitHub Actions workflow (`web-build` running `npm install`, `npm run typecheck`, `npm run build` → `go-test-and-build` downloading `web/dist`, running `go vet ./...`, `go test -v -race ./...`, and cross-compiling `dist/new-agent-linux-arm64`).
- `.gitignore`: Ignores local runtime data, SQLite WAL files, compiled `dist/`, `web/node_modules/`, and compiled Vite assets while keeping placeholder `web/dist/index.html`.

## Verification Performed (Without Compiling)

- Verified `docs/reference-audit.md` pinned commit SHAs directly against read-only `.git/refs/heads/main` of `Octopus-SI-OS`, `openclaw`, and `hermes-agent`, and spot-checked sampled source files (`octopus-verifiers/src/lib.rs`, `openclaw/src/agents/lanes.ts`, `hermes-agent/agent/conversation_loop.py`) via `read_file`.
- Validated JSON syntax of `web/package.json` and `web/tsconfig.json` via `python3 -c 'import json; ...'`.
- Verified via read-only static script that every Go import across all `.go` files is stdlib, internal to `github.com/local/new-agent`, or already declared in `go.mod`/`go.sum` (`missing=[]` across all 14 `.go` files).
- Cross-checked all frontend `/api/*` endpoint paths in `web/src/api.ts` and `web/src/App.tsx` against registered routes in `internal/api/server.go`, and hand-audited Go/TypeScript imports, method signatures, and DOM event listener typings (caught and fixed `duration_ms` accumulation bug in `runtime.go` and `EventListener` typing + SSE reconnect churn in `App.tsx`).
- **CI verification**: GitHub Actions run `48444548900` completed successfully for commit `4ba4b0b6be96152e6ce7b92b8a3d35b90cb1e2f4`; all frontend and Go checks, ARM64 build, and artifact upload passed.
- **Not verified**: no live third-party provider call, deployment on Raspberry Pi/Alpine, or runtime benchmark has been performed. No local compile/build/test commands were run, per mandatory override.

## Observed Blockers

1. **Live provider credentials are absent**: no `OPENAI_API_KEY` / `NEW_AGENT_API_KEY` is configured. M1 is fixture-verified in CI; validating against a real provider requires credentials supplied through the approved secret/configuration path.
2. **M2/M3 remain unimplemented**: subtasks, scheduling, durable pause/resume and broader memory/tool/deployment work are still pending.

## Next Step

1. Proceed to M2: explicit subtask delegation (`parent_task_id` wakeups without holding global turn slots), cron scheduler (`schedules` table + `robfig/cron/v3`), and restart/reconciliation tests.
2. Run the required CI workflow after each meaningful M2 change; never compile or test locally.
3. Validate a real provider and Raspberry Pi/Alpine deployment when credentials and target-device access are available.
