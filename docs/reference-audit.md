# Reference Audit & Architecture Mapping (M0)

Audit Date: 2026-12-10  
Scope: Read-only audit of three reference repositories (`Octopus-SI-OS`, `openclaw`, `hermes-agent`) against observed source/docs/tests on disk. Upstream tests were **not executed** in this workspace (noted in Status column).

## Pinned Research Versions

| Repo | Branch | Commit SHA | Commit Date | License |
| --- | --- | --- | --- | --- |
| `Octopus-SI-OS` | `main` | `132938917e13b1ea63f1eb53203ea6d42fe1d5d1` | `2026-12-10 02:53:36 +0300` | MIT (`Copyright (c) 2026 Octopus contributors`) |
| `openclaw` | `main` | `92a58b61ba1311d09176dcfacac3c5e76bebd3af` | `2026-12-09 15:56:40 -0800` | MIT (`Copyright (c) 2026 OpenClaw Foundation`) |
| `hermes-agent` | `main` | `d294e7ce16ffcaf58b582ab93d06261f1cb7eae6` | `2026-12-09 18:43:02 -0500` | MIT (`Copyright (c) 2025 Nous Research`) |

---

## Source → Mechanism → New Implementation → Acceptance Mapping

### 1. Octopus-SI-OS (Persistent Goals, Ledger/Events/Artifacts, Recovery, Permissions, Verifiers)

| Source Path & Commit | Observed Mechanism (Doc vs Read Code/Tests) | `new-agent` Implementation | Acceptance Test |
| --- | --- | --- | --- |
| `docs/architecture.md` (`1329389`) | **Doc:** Goal-scoped execution environments (`EE`), runs exchange typed artifacts across declared `System`/`World` interfaces rather than a single prompt loop. | `internal/domain` models `Session`, `Task`, `Run`, `Step`, `ToolInvocation`, `Event`, `Artifact` separately. | `internal/store/store_test.go`: task/run/step/artifact creation & relational integrity. |
| `crates/octopus-run-record/src/lib.rs`, `crates/octopus-ledger/src/lib.rs`, `docs/ledger-recovery.md` (`1329389`) | **Read code/doc:** `CheckpointRecord` (`id`, `run`, `trace`, `epoch`), `ArtifactBinding`, `Seq`, `Lamport`, `ContentHash` blob store; `docs/ledger-recovery.md` documents WAL/SQLite index hints backed by authoritative movement records and digest-verified blobs (`capability-proofs/v1/<digest>`). | `internal/store`: SQLite (WAL mode) as single transactional authority for `tasks`, `runs`, `steps`, `events`, `artifacts`, `tool_invocations`; large files stored on disk with SHA-256 digest & byte size in `artifacts`. | `internal/store/store_test.go`: SHA-256 artifact integrity + transactional event sequencing. |
| `crates/octopus-runtime/src/lib.rs`, `crates/octopus-runtime/tests/checkpoint_coordinate_replay.rs` (`1329389`) | **Read code + test path:** Runtime tracks `GrantEpoch`, `InterfaceArrivalTarget`, cancellation tokens, and replay from checkpoint coordinates. | `internal/runtime`: `Task.revision` / `Run.attempt_id` fencing so late results from superseded/cancelled runs never overwrite newer task state; startup reconciliation resumes active tasks. | `internal/runtime/runtime_test.go`: kill/restart recovery without repeating finished steps; stale-run fencing. |
| `crates/octopus-verifiers/src/lib.rs`, `crates/octopus-verifiers/tests/process_sandbox_mode.rs` (`1329389`) | **Read code + test path:** `VerifierDescriptor` (`authority`, `timeout_ms`), `VerifierCancellation`, `VerificationVerdict`, fail-closed verified artifact admission; process authority isolates execution. | `internal/tools` + `internal/runtime`: acceptance checks bind to real file/command/HTTP evidence (`Artifact` or verifier output), not just model self-report; tool timeouts, output limits, and workspace path policy enforced in `ToolRunner`. | `internal/tools/tools_test.go` + M1 E2E test: task completes only after workspace file/artifact verification passes. |

### 2. OpenClaw (Gateway, Multi-Client Sync, Session Lanes, Cron Reconciliation, Subagents, Tools)

| Source Path & Commit | Observed Mechanism (Doc vs Read Code/Tests) | `new-agent` Implementation | Acceptance Test |
| --- | --- | --- | --- |
| `src/gateway/browser-pair-http.ts`, `src/gateway/browser-pair-http.test.ts`, `src/gateway/server-active-work.test.ts` (`92a58b6`) | **Read code + test path:** Rate-limited pairing flow, device identity verification, origin checks, and Gateway HTTP/WS endpoints. | `internal/api`: token/pairing auth (`POST /api/auth/pair`), bearer/cookie session, `GET /api/events` SSE with monotonic `seq` + `Last-Event-ID` catchup and `GET /api/snapshot` full state sync; secrets never logged or embedded in frontend bundle. | `internal/api/api_test.go`: auth enforcement, two clients reconnecting via SSE `Last-Event-ID` & snapshot consistency. |
| `src/agents/lanes.ts`, `src/agents/lanes.test.ts`, `src/agents/queued-file-writer.ts` (`92a58b6`) | **Read code + test path:** Per-session nested lanes (`nested:<sessionKey>`) serialize active writers, while cron/subagent lanes avoid self-deadlock when nested work spawns. | `internal/runtime/scheduler.go`: single active writer mutex/lane per session + global bounded semaphore (`max_agent_turns=2`, `max_heavy_tools=1`), releasing turn slot while waiting on subtasks/long tools. | `internal/runtime/runtime_test.go`: concurrent session serialization + parent/subtask non-deadlock under 2-turn cap. |
| `src/cron/schedule.ts`, `src/cron/service/jobs-scheduling.ts`, `src/cron/service/active-run-cancellation.test.ts` (`92a58b6`) | **Read code + test path:** `Cron` expression evaluation, `resolveCronRestartRetryAtMs` backoff & floor (`MIN_REFIRE_GAP_MS`), active run reservation & cancellation fences (`ownsCronRunMarker`). | `internal/runtime/scheduler.go` + `schedules` table: unified event-driven timer/cron loop firing in background without active web clients, plus configurable catch-up policy on restart. | `internal/runtime/scheduler_test.go`: scheduled job fires with zero WS/SSE clients; restart catch-up respects policy. |
| `src/agents/subagents/`, `docs/agent-runtime-architecture.md` (`92a58b6`) | **Read doc + paths:** Subagent lifecycle, terminal outcomes, requester attachment cleanup, and model runtime generation snapshots. | `internal/runtime`: explicit `parent_task_id` subtasks with isolated run context, deliverable criteria, and completion event waking parent task. | `internal/runtime/subtask_test.go`: subtask execution & parent aggregation. |

### 3. Hermes-Agent (Phased Loop, Context Compaction, Long-Term Memory, Progressive Skills, Tool Backends)

| Source Path & Commit | Observed Mechanism (Doc vs Read Code/Tests) | `new-agent` Implementation | Acceptance Test |
| --- | --- | --- | --- |
| `agent/conversation_loop.py`, `tests/agent/test_413_compression.py` (`d294e7c`) | **Read code + test path:** Phased `run_conversation` loop (preflight gate, request assembly, streaming API call, tool round, error retry/backoff, finalization). | `internal/runtime/runner.go`: multi-phase persistent task loop (plan/act/tool/verify/finalize) with retry backoff, loop-progress guard, and budget tracking. | `internal/runtime/runtime_test.go`: 5+ step task advances autonomously without user nudges; bounded failure retries. |
| `agent/prompt_builder.py`, `agent/context_compressor.py` (`d294e7c`) | **Read code:** Stateless system prompt assembly (identity, context files, skills index) + `ContextEngine`/compressor protecting head goal & tail turns while summarizing middle turns without mutating raw history. | `internal/context`: builds bounded model input view from `Task` goal/constraints/next_step, active persona, matched memory, skill index, and recent paired tool calls/results; raw session messages stay immutable in SQLite. | `internal/context/context_test.go`: compaction preserves goal, latest user correction, unfinished steps, and tool-call/result pairs. |
| `agent/memory_manager.py`, `hermes_state.py`, `tools/memory_tool.py` (`d294e7c`) | **Read code:** SQLite persistence + memory provider fan-out (`MemoryManager`), bounded context injection, FTS/search across sessions. | `internal/store` + `internal/memory`: SQLite FTS5 / bounded query across `memories` (`user_pref`, `agent_setting`, `project_knowledge`, `task_exp`) with source, scope, timestamp, version, overwrite-on-correction, delete, and `VectorStore` extension interface. | `internal/store/memory_test.go`: Chinese & English memory search, correction override, deletion. |
| `tools/skills_tool.py`, `tests/tools/` (`d294e7c`) | **Read code:** Progressive disclosure for `SKILL.md` (YAML frontmatter + instructions + optional `scripts/`): index returns name/description only; `skill_view` loads full body on demand; directory mtime/TTL cache. | `internal/skills`: loads `SKILL.md` frontmatter index into context; `skill_load` tool reads full `SKILL.md` + scripts on demand; candidate skill creation, versioning, failure count, and rollback. | `internal/skills/skills_test.go`: progressive load, version increment, rollback. |

---

## Notes on Verification & Adaptation Choices

1. **Upstream tests not run here**: Only read-only code inspection was performed on the three upstream checkouts; verification in `new-agent` relies on Go unit/integration tests, deterministic fault-injection fixtures, and real-environment builds/runs on this Alpine ARM64 host.
2. **Runtime stack fit for Raspberry Pi 5 (2 GiB RAM, Alpine ARM64)**: Instead of Rust (`Octopus-SI-OS`, heavy compile footprint) or Node/Python monoliths (`openclaw`/`hermes-agent`), `new-agent` uses a single Go binary with embedded React/Vite static assets and pure-Go SQLite (`modernc.org/sqlite` in WAL mode), keeping idle RAM low and avoiding runtime Node/Python dependencies unless a specific tool invokes them.
