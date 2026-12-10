# Project Checkpoint — new-agent

Updated: 2026-12-10 (M2 vertical slice implemented; static audit only — pending remote CI verification)  
Host: Alpine Linux v3.24.4 (`aarch64`, `6.18.64-0-rpi`, 1984 MiB RAM, ~496 MiB exec ceiling)  
Toolchains present on host (not invoked for compilation/tests per user override): `go1.26.11 linux/arm64`, `node v24.22.3`, `npm 11.12.1`, `sqlite3 3.53.4`, `chromium 158.0.8127.36`

## Mandatory User Override & Publishing Constraints

- **DO NOT COMPILE LOCALLY**: Never run `go build`, `go test`, `go vet`, `npm/pnpm/yarn build`, `vite build`, `tsc`, `make`, or any other compilation/build/test command on this host.
- **Remote CI Only (Gated by Authorization)**: Required builds and tests are defined in `.github/workflows/ci.yml` for GitHub Actions. Do **not** initialize/publish a public repository, push code, or dispatch workflows without explicit user authorization.
- **Memory & Process Discipline**: Single serial agent only; no subagents, no Chromium/browser runs, no full-tree dumps, no full clones, bounded outputs only. Existing read-only checkouts under `/root/.gemini/antigravity-cli/brain/2b7146f7-7672-48c6-9999-21b5df197ae8/scratch/refs/{Octopus-SI-OS,openclaw,hermes-agent}` were inspected read-only and never modified.

## Milestone Status

- [x] **M0**: Pinned reference repos (`Octopus-SI-OS@1329389`, `openclaw@92a58b6`, `hermes-agent@d294e7c`) and wrote `docs/reference-audit.md` (re-verified commit SHAs and key sampled paths directly against read-only checkouts on 2026-12-10).
- [x] **M1**: Web goal → persistent task → configurable provider → tool execution → artifact verification → web display (**fixture-backed CI verified; live-provider credential validation remains outstanding**).
  - **GitHub Actions**: run `48444548900` on commit `4ba4b0b6be96152e6ce7b92b8a3d35b90cb1e2f4` passed on 2026-12-10: frontend typecheck/build, `go vet ./...`, `go test -v -race ./...`, Linux ARM64 build, and artifact upload.
- [ ] **M2**: Parent-child subtask lifecycle, persistent cron scheduler, recovery/event/cancel boundaries & deterministic tests (**code & tests written on 2026-12-10; NOT yet compiled or executed — awaiting remote GitHub Actions CI verification**).
- [ ] **M3**: Persona, memory (SQLite + Chinese search), progressive skills, MCP tool call, browser flow, responsive multi-device UI, ARM64 package & deployment/benchmarks.

## Exact Files Changed in M2 Slice (2026-12-10)

### Edited
- `internal/domain/models.go`: Added `CatchupPolicy` (`skip`, `run_once`) and `Schedule` domain models.
- `internal/store/migrations.go`: Added migration v3 (`m2_subtask_and_schedule_indexes`) adding `constraints`/`acceptance_criteria` columns to `schedules` and indexes `idx_tasks_parent`, `idx_schedules_enabled_next`.
- `internal/store/store.go`:
  - Added typed sentinel errors (`ErrInvalidInput`, `ErrInvalidTransition`) and `ControlResult`.
  - Added `ListChildTasks`, `UpdateTaskFromRunWithWakeup`, and `ParkTaskForSubtasks` (transactional SQLite parent `waiting` park and child-terminal `subtask.finished` / `task.woken` parent wakeup with UTF-8-safe summaries and FK-safe step recording).
  - Added `ApplyUserControlDetailed` with parent-to-child cascade cancellation, child-cancel parent wakeup, clean superseding of active runs on `steer`, and strict terminal-state transition guards.
  - Hardened `StartRun` to reject non-runnable statuses with `ErrInvalidTransition`.
  - Fixed `ReconcileOnStartup` to broadcast events in FIFO order strictly post-commit, finalize `cancelling` tasks to `cancelled`, preserve `paused`/`cancelled` tasks without re-queuing, and wake `waiting` parents whose subtasks already reached terminal states before restart.
- `internal/tools/tools.go`: Added `SessionID` and `ActionID` to `ToolContext` and `SubtaskID` to `ToolResult` so `spawn_subtask` replays preserve created child IDs from persisted `ToolInvocation.ResultJSON`.
- `internal/context/builder.go`: Included `Parent Task ID` for subtasks and `## Subtasks` summary (status, error reason, verified artifacts) for parent tasks without mutating raw history.
- `internal/runtime/runtime.go`:
  - Registered built-in `spawn_subtask` tool; wired injectable clock (`SetClock`), startup `ReconcileSchedules`, and event-driven `schedulerLoop`.
  - Isolated subtask execution lanes (`subtask:<taskID>`) from session lanes (`session:<sessionID>`) to prevent parent/child deadlocks.
  - Parked parents into `TaskWaiting` after spawning subtasks (releasing both global turn slot and lane lock before enqueuing children) and re-enqueued woken parents on child completion/failure/cancellation.
- `internal/api/server.go`: Added authenticated schedule endpoints (`GET/POST /api/schedules`, `GET/PATCH/DELETE /api/schedules/{id}`), included `schedules` in `GET /api/snapshot` and `subtasks` in `GET /api/tasks/{id}`, and returned structured boundary errors (`{"code": ..., "error": ...}`).
- `internal/store/store_test.go`: Added `TestReconcileOnStartupPreservesPausedAndCancelled` and `TestScheduleStoreTriggerIdempotency` (**unexecuted locally**).
- `internal/api/api_test.go`: Added `TestAPISchedulesCRUDAndStructuredErrors` (**unexecuted locally**).
- `web/src/types.ts`, `web/src/api.ts`, `web/src/App.tsx`, `web/src/styles.css`: Added `Schedule` / `WakeupCondition` types, schedule CRUD API helpers, Schedules management view (create, list, enable/disable, delete, jump to `last_task_id`), parent/subtask navigation in Task Inspector, and M2 SSE event listeners.
- `docs/checkpoint.md`: Updated checkpoint with M2 slice inventory, unexecuted test inventory, static audit results, and CI requirements.

### Added
- `internal/store/schedules.go`: Transactional SQLite CRUD, `AdvanceScheduleNextRun` (with `schedule.skipped` events), and atomic `TriggerScheduleRun` (creating Task + initial user Message + advancing `last_run_at`/`next_run_at`/`last_task_id` with deterministic slot idempotency key `schedule:<id>:<slot_unix>`).
- `internal/runtime/subtask.go`: `spawn_subtask` tool with max nesting depth guard (`maxSubtaskDepth = 3`) and deterministic action-based idempotency key (`subtask:<action_id>`).
- `internal/runtime/scheduler.go`: Persistent cron scheduler built on existing `github.com/robfig/cron/v3` dependency (`Minute|Hour|Dom|Month|Dow|Descriptor`), timer-driven non-busy-wait loop woken via `schedNotify`, and `ReconcileSchedules` / `ProcessDueSchedules` supporting `skip` and `run_once` catchup policies.
- `internal/runtime/subtask_test.go`: Added `TestSubtaskSlotReleaseWakeupAndVerification`, `TestSubtaskFailureAndCancelWakeParent`, `TestSubtaskIdempotentReplayAndStaleRunFencing`, and `TestPauseAndCancelSurviveRestartWithoutRequeue` (**unexecuted locally**).
- `internal/runtime/scheduler_test.go`: Added `TestSchedulerCatchupPoliciesAndRestartIdempotency` and `TestSchedulerBackgroundTimerWithoutClients` (**unexecuted locally**).

## Tests Written in M2 (NOT Executed Locally — Must Pass in Remote CI)

- `internal/store`: `TestReconcileOnStartupPreservesPausedAndCancelled`, `TestScheduleStoreTriggerIdempotency`
- `internal/runtime`: `TestSubtaskSlotReleaseWakeupAndVerification`, `TestSubtaskFailureAndCancelWakeParent`, `TestSubtaskIdempotentReplayAndStaleRunFencing`, `TestPauseAndCancelSurviveRestartWithoutRequeue`, `TestSchedulerCatchupPoliciesAndRestartIdempotency`, `TestSchedulerBackgroundTimerWithoutClients`
- `internal/api`: `TestAPISchedulesCRUDAndStructuredErrors`

(Existing M1 tests preserved unchanged: `TestStoreLifecycleAndFencing`, `TestM1GoalToVerifiedArtifactE2E`, `TestCompletionGateBlocksUnverifiedClaim`, `TestAPIAuthTaskLifecycleAndSSE`.)

## Verification Performed (Static Only — Without Compiling)

- Verified all 19 `.go` files import only stdlib, internal packages, or dependencies already declared in `go.mod`/`go.sum` (including `github.com/robfig/cron/v3 v3.0.1`, whose `parser.go` and `constantdelay.go` APIs were inspected directly in the module cache); zero missing or unused Go imports found.
- Cross-checked SQL schema & queries: `taskCols` (18 cols) vs `scanTask` (18 args), `scheduleCols` (14 cols) vs `scanSchedule` (14 args), all `INSERT` column/value counts across `store.go` and `schedules.go`, and FK constraint safety (specifically ensuring `steps.run_id` references an existing `runs.id` when recording parent wakeup steps).
- Cross-checked exported Go symbols across packages (`domain`, `store`, `tools`, `provider`, `context`, `runtime`, `api`) and verified all frontend `/api/*` paths in `web/src/api.ts` match registered routes in `internal/api/server.go`.
- Verified `web/src/api.ts` and `web/src/App.tsx` have zero unused TypeScript imports and valid JSON in `web/package.json` / `web/tsconfig.json`.
- **Not verified locally**: Zero `go build`/`go test`/`go vet`/`tsc`/`vite build` commands were run on this host per mandatory user override.

## Observed Blockers

1. **Local compilation/testing prohibited**: All M2 Go and TypeScript changes and the 9 new M2 tests have not yet been compiled or executed; they must be verified by GitHub Actions CI.
2. **Live provider credentials are absent**: No `OPENAI_API_KEY` / `NEW_AGENT_API_KEY` is configured; live-provider validation remains pending.
3. **M3 remains unimplemented**: Persona, SQLite/Chinese memory, progressive skills, MCP, browser automation, and Raspberry Pi/Alpine deployment/benchmarks are out of scope for M2.

## Next Step & Required CI Verification Items

1. Commit and push M2 changes (handled by parent orchestration / authorized workflow) and run `.github/workflows/ci.yml`:
   - `web-build`: `npm install`, `npm run typecheck` (`tsc --noEmit`), `npm run build` (`vite build`)
   - `go-test-and-build`: `go vet ./...`, `go test -v -race ./...` (verifying all M1 + 9 new M2 tests pass with `-race` enabled), and `GOOS=linux GOARCH=arm64 go build`
2. Fix any compiler/typecheck/race issues surfaced by CI before marking M2 verified.
3. After M2 CI passes, proceed to M3 vertical slices or live-provider / Pi 5 validation as directed.
