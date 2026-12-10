# Project Checkpoint — new-agent

Updated: 2026-12-10 (M3 code CI passed on bb4f89a53d02155c27e0e6684e5ccd95ab45bf2b, run 48450744822; lockfile-export CI passed on 07d28e05156c5380479955584a90b115c1fa7130, run 48451193156; CI-resolved go.mod/go.sum synced locally and await commit/final CI; no local build/test/browser runs)  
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
- [x] **M3 software vertical slice** *(GitHub Actions verified on commit bb4f89a53d02155c27e0e6684e5ccd95ab45bf2b, run 48450744822; browser API compatibility fixed after initial failed run 48450457163. Lockfile-export workflow passed on 07d28e05156c5380479955584a90b115c1fa7130, run 48451193156. V1 NOT complete: live targets/deployment and browser egress hardening remain)*:
  - Implemented in this turn: Persona CRUD/active uniqueness/import-export, SQLite Memory CRUD/bounded Chinese search/correction/soft-delete, Progressive Skills metadata/on-demand body/versioning/failure counter/rollback/dir-sync, official Go MCP SDK (`github.com/modelcontextprotocol/go-sdk v1.8.0`) stdio client + deterministic MCP fixture, `chromedp` (`github.com/chromedp/chromedp v0.24.1`) SSRF-guarded browser tool + CI headless Chrome test, Web UI panels, and Alpine OpenRC / Debian ARM64 systemd / WAL backup-restore deployment docs.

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

## Explicit Unverified / Blocked Real-Target Items (V1 NOT Complete)

1. **Live LLM Provider**: No real `OPENAI_API_KEY` / `NEW_AGENT_API_KEY` configured or validated against a live model endpoint; only deterministic mock/fixture providers are tested in CI.
2. **Real User MCP Servers**: Real user MCP servers are **not authorized or configured**. `internal/mcp/fixture.go` (`cmd/mcp-fixture`) is strictly a deterministic local protocol test fixture, **not** a third-party production integration.
3. **Real External Browser Targets**: CI validates real headless Chrome only against a local `httptest` interactive page via test-only origin injection; live external public websites have not been tested.
4. **Real Hardware & Service Deployment**: Alpine OpenRC (`deploy/openrc/*`), Debian ARM64 systemd (`deploy/systemd/*`), logrotate, WAL backup/restore (`deploy/scripts/backup-restore.sh`), Raspberry Pi 5 runtime execution, and ARM64 memory/latency benchmarks have **not** been tested on physical hardware.
5. **Committed dependency lockfiles**: CI generated and uploaded the `go mod tidy`-resolved `go.mod` and `go.sum`; these are synced into the workspace and still need to be committed and validated by a subsequent Actions run.

6. **Browser network boundary**: Current SSRF checks validate the initial and final page URLs, but do not enforce a network-level policy for all subresource requests and DNS rebinding between validation and Chromium resolution. Do not treat this as a hardened browser sandbox for untrusted production browsing; add and CI-verify an egress-filtering proxy/isolation boundary before enabling that use.

## Next Step

1. Commit the CI-generated `go.mod` / `go.sum` files and updated checkpoint, then verify the resulting head with GitHub Actions.
2. Harden the browser's actual outbound network path against subresource SSRF and DNS rebinding, with tests in GitHub Actions only.
3. Validate live provider credentials and explicitly configured user MCP services only when available/authorized.
4. Validate Raspberry Pi 5 / Debian ARM64 service deployment, backup/restore, and resource/performance baselines on real target hardware. Until then M3's code slice is CI-verified, but V1 remains incomplete.
