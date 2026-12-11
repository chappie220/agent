export type TaskStatus =
  | 'queued'
  | 'running'
  | 'waiting'
  | 'paused'
  | 'cancelling'
  | 'cancelled'
  | 'reconcile_pending'
  | 'completed'
  | 'failed';

export type TaskMode = 'conversation' | 'execution';

export interface Session {
  id: string;
  title: string;
  created_at: string;
  updated_at: string;
}

export interface TaskBudget {
  max_steps: number;
  max_tool_calls: number;
  max_tokens: number;
  max_cost_usd: number;
}

export interface TaskUsage {
  steps: number;
  tool_calls: number;
  tokens_in: number;
  tokens_out: number;
  cost_usd: number;
  duration_ms: number;
}

export interface WakeupCondition {
  kind: string;
  ref_id?: string;
  wake_at?: string;
  condition?: string;
}

export interface Task {
  id: string;
  session_id: string;
  parent_task_id?: string;
  mode?: TaskMode;
  title: string;
  goal: string;
  constraints?: string;
  acceptance_criteria?: string;
  next_step?: string;
  status: TaskStatus;
  revision: number;
  active_run_id?: string;
  error_reason?: string;
  budget: TaskBudget;
  usage: TaskUsage;
  wakeup?: WakeupCondition;
  idempotency_key?: string;
  created_at: string;
  updated_at: string;
}

export interface Run {
  id: string;
  task_id: string;
  session_id: string;
  attempt_no: number;
  revision: number;
  status: string;
  error?: string;
  started_at: string;
  finished_at?: string;
}

export interface Step {
  id: string;
  task_id: string;
  run_id: string;
  seq: number;
  kind: string;
  title: string;
  status: string;
  summary?: string;
  next_step?: string;
  created_at: string;
}

export interface ToolInvocation {
  id: string;
  action_id: string;
  attempt_id: string;
  task_id: string;
  run_id: string;
  step_id?: string;
  tool_name: string;
  args_json: string;
  status: string;
  result_json?: string;
  error?: string;
  artifact_ids?: string[];
  created_at: string;
  updated_at: string;
}

export interface Artifact {
  id: string;
  task_id: string;
  run_id: string;
  name: string;
  kind: string;
  path: string;
  sha256: string;
  size_bytes: number;
  mime_type: string;
  verified: boolean;
  created_at: string;
}

export interface CompletionEvidence {
  id: string;
  task_id: string;
  run_id: string;
  criterion_fingerprint: string;
  criterion_text: string;
  artifact_id: string;
  artifact_path: string;
  artifact_sha256: string;
  evidence_kind: string;
  created_at: string;
}

export interface Message {
  id: string;
  session_id: string;
  task_id?: string;
  role: 'system' | 'user' | 'assistant' | 'tool' | string;
  content: string;
  tool_calls_json?: string;
  tool_call_id?: string;
  tool_name?: string;
  created_at: string;
}

export interface ProviderConfig {
  name: string;
  protocol?: string;
  resolved_protocol?: string;
  base_url: string;
  origin?: string;
  model: string;
  reasoning_effort?: string;
  has_key: boolean;
  credential_source?: string;
  env_key_conflict?: boolean;
  field_sources?: Record<string, string>;
  locked_fields?: string[];
}

export type CatchupPolicy = 'skip' | 'run_once';

export interface Schedule {
  id: string;
  session_id: string;
  title: string;
  cron_expr: string;
  goal: string;
  constraints?: string;
  acceptance_criteria?: string;
  enabled: boolean;
  catchup_policy: CatchupPolicy;
  last_run_at?: string;
  next_run_at?: string;
  last_task_id?: string;
  created_at: string;
  updated_at: string;
}

export interface AgentPersona {
  id: string;
  name: string;
  identity: string;
  background: string;
  speaking_style: string;
  relationship: string;
  current_scene: string;
  preferences: string;
  example_dialogue: string;
  active: boolean;
  updated_at: string;
}

export interface Memory {
  id: string;
  category: string;
  scope: string;
  key: string;
  content: string;
  source?: string;
  version: number;
  superseded_by?: string;
  deleted: boolean;
  created_at: string;
  updated_at: string;
}

export interface MemoryMigrationRecord {
  id: string;
  source_memory_id: string;
  source_scope: string;
  source_key: string;
  source_category: string;
  source_content: string;
  original_source?: string;
  target_memory_id: string;
  target_session_id: string;
  target_scope: string;
  conflict_resolution: string;
  superseded_memory_ids?: string[];
  reverted_by_migration_id?: string;
  created_at: string;
}

export interface MemoryMigrationPreview {
  preview_version: string;
  memory: Memory;
  target_session_id: string;
  target_scope: string;
  has_conflict: boolean;
  conflicts: Memory[];
}

export interface SkillSummary {
  name: string;
  description: string;
  version: number;
  enabled: boolean;
  failure_count: number;
  source_path?: string;
  updated_at: string;
}

export interface Skill extends SkillSummary {
  body_markdown: string;
  previous_body?: string;
}

export interface MCPServerStatus {
  name: string;
  command: string;
  connected: boolean;
  tool_names: string[];
}

export type ToolApprovalStatus =
  | 'pending'
  | 'approved'
  | 'rejected'
  | 'expired'
  | 'cancelled'
  | 'consumed';

export interface ToolApproval {
  id: string;
  session_id: string;
  task_id: string;
  run_id: string;
  step_id?: string;
  action_id: string;
  tool_name: string;
  args_sha256: string;
  args_summary: string;
  task_title?: string;
  risk_score: number;
  review_reason: string;
  review_model?: string;
  status: ToolApprovalStatus;
  decision_note?: string;
  expires_at: string;
  decided_at?: string;
  consumed_at?: string;
  created_at: string;
  updated_at: string;
}

export interface ToolReviewStatus {
  mode: string;
  configured: boolean;
  model?: string;
  endpoint: string;
  bypass: boolean;
  error?: string;
}

export interface SnapshotResponse {
  app_name: string;
  session_id: string;
  latest_seq: number;
  sessions: Session[];
  tasks: Task[];
  messages: Message[];
  schedules: Schedule[];
  active_persona?: AgentPersona | null;
  personas?: AgentPersona[];
  memories?: Memory[];
  skills?: SkillSummary[];
  mcp_servers?: MCPServerStatus[];
  provider: ProviderConfig;
  pending_approvals?: ToolApproval[];
  tool_review?: ToolReviewStatus;
}

export interface TaskDetailResponse {
  task: Task;
  runs: Run[];
  steps: Step[];
  invocations: ToolInvocation[];
  artifacts: Artifact[];
  evidence?: CompletionEvidence[];
  subtasks: Task[];
  approvals?: ToolApproval[];
}

export interface AuthStatusResponse {
  authenticated: boolean;
  app_name: string;
}

export interface ServerEvent {
  seq: number;
  session_id?: string;
  task_id?: string;
  run_id?: string;
  type: string;
  payload: unknown;
  created_at: string;
}
