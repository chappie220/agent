package domain

import (
	"encoding/json"
	"time"
)

type TaskStatus string

const (
	TaskQueued           TaskStatus = "queued"
	TaskRunning          TaskStatus = "running"
	TaskWaiting          TaskStatus = "waiting"
	TaskPaused           TaskStatus = "paused"
	TaskCancelling       TaskStatus = "cancelling"
	TaskCancelled        TaskStatus = "cancelled"
	TaskReconcilePending TaskStatus = "reconcile_pending"
	TaskCompleted        TaskStatus = "completed"
	TaskFailed           TaskStatus = "failed"
)

type TaskMode string

const (
	TaskModeConversation TaskMode = "conversation"
	TaskModeExecution    TaskMode = "execution"
)

type RunStatus string

const (
	RunRunning   RunStatus = "running"
	RunWaiting   RunStatus = "waiting"
	RunPaused    RunStatus = "paused"
	RunCancelled RunStatus = "cancelled"
	RunCompleted RunStatus = "completed"
	RunFailed    RunStatus = "failed"
	RunOrphaned  RunStatus = "orphaned"
)

type InvocationStatus string

const (
	InvocationIntent           InvocationStatus = "intent"
	InvocationRunning          InvocationStatus = "running"
	InvocationSucceeded        InvocationStatus = "succeeded"
	InvocationFailed           InvocationStatus = "failed"
	InvocationCancelled        InvocationStatus = "cancelled"
	InvocationReconcilePending InvocationStatus = "reconcile_pending"
)

type Session struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type TaskBudget struct {
	MaxSteps     int     `json:"max_steps"`
	MaxToolCalls int     `json:"max_tool_calls"`
	MaxTokens    int64   `json:"max_tokens"`
	MaxCostUSD   float64 `json:"max_cost_usd"`
}

type TaskUsage struct {
	Steps              int     `json:"steps"`
	ToolCalls          int     `json:"tool_calls"`
	TokensIn           int64   `json:"tokens_in"`
	TokensOut          int64   `json:"tokens_out"`
	CostUSD            float64 `json:"cost_usd"`
	DurationMs         int64   `json:"duration_ms"`
	EstimatedCostTurns int     `json:"estimated_cost_turns,omitempty"`
	UnknownCostTurns   int     `json:"unknown_cost_turns,omitempty"`
}

// TaskBudgetLedger tracks persistent shared budget usage, active child reservations
// (estimates/holds that prevent double-spending across parent and concurrent subtasks),
// and remaining available capacity for a task tree rooted at RootTaskID.
// Post-response token/cost accounting reflects actual provider usage rather than exact
// pre-charge estimates; overruns beyond MaxTokens/MaxCostUSD stop all further turns/tools.
type TaskBudgetLedger struct {
	RootTaskID         string    `json:"root_task_id"`
	MaxSteps           int       `json:"max_steps"`
	MaxToolCalls       int       `json:"max_tool_calls"`
	MaxTokens          int64     `json:"max_tokens"`
	MaxCostUSD         float64   `json:"max_cost_usd"`
	UsedSteps          int       `json:"used_steps"`
	UsedToolCalls      int       `json:"used_tool_calls"`
	UsedTokens         int64     `json:"used_tokens"`
	UsedCostUSD        float64   `json:"used_cost_usd"`
	EstimatedCostTurns int       `json:"estimated_cost_turns,omitempty"`
	UnknownCostTurns   int       `json:"unknown_cost_turns,omitempty"`
	ReservedSteps      int       `json:"reserved_steps"`
	ReservedToolCalls  int       `json:"reserved_tool_calls"`
	ReservedTokens     int64     `json:"reserved_tokens"`
	ReservedCostUSD    float64   `json:"reserved_cost_usd"`
	AvailableSteps     int       `json:"available_steps"`
	AvailableToolCalls int       `json:"available_tool_calls"`
	AvailableTokens    int64     `json:"available_tokens"`
	AvailableCostUSD   float64   `json:"available_cost_usd"`
	UpdatedAt          time.Time `json:"updated_at"`
}

type WakeupCondition struct {
	Kind      string `json:"kind"` // "", "subtask", "timer", "external", "reconcile"
	RefID     string `json:"ref_id,omitempty"`
	WakeAt    string `json:"wake_at,omitempty"`
	Condition string `json:"condition,omitempty"`
}

type Task struct {
	ID                 string           `json:"id"`
	SessionID          string           `json:"session_id"`
	ParentTaskID       string           `json:"parent_task_id,omitempty"`
	Mode               TaskMode         `json:"mode"`
	Title              string           `json:"title"`
	Goal               string           `json:"goal"`
	Constraints        string           `json:"constraints,omitempty"`
	AcceptanceCriteria string           `json:"acceptance_criteria,omitempty"`
	NextStep           string           `json:"next_step,omitempty"`
	Status             TaskStatus       `json:"status"`
	Revision           int64            `json:"revision"`
	ActiveRunID        string           `json:"active_run_id,omitempty"`
	ErrorReason        string           `json:"error_reason,omitempty"`
	Budget             TaskBudget       `json:"budget"`
	Usage              TaskUsage        `json:"usage"`
	Wakeup             *WakeupCondition `json:"wakeup,omitempty"`
	IdempotencyKey     string           `json:"idempotency_key,omitempty"`
	CreatedAt          time.Time        `json:"created_at"`
	UpdatedAt          time.Time        `json:"updated_at"`
}

type Run struct {
	ID         string     `json:"id"`
	TaskID     string     `json:"task_id"`
	SessionID  string     `json:"session_id"`
	AttemptNo  int        `json:"attempt_no"`
	Revision   int64      `json:"revision"`
	Status     RunStatus  `json:"status"`
	Error      string     `json:"error,omitempty"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

type Step struct {
	ID        string    `json:"id"`
	TaskID    string    `json:"task_id"`
	RunID     string    `json:"run_id"`
	Seq       int       `json:"seq"`
	Kind      string    `json:"kind"` // plan, model, tool, verify, control, finalize
	Title     string    `json:"title"`
	Status    string    `json:"status"` // started, completed, failed, skipped
	Summary   string    `json:"summary,omitempty"`
	NextStep  string    `json:"next_step,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

type ToolInvocation struct {
	ID           string           `json:"id"`
	ActionID     string           `json:"action_id"`
	AttemptID    string           `json:"attempt_id"`
	TaskID       string           `json:"task_id"`
	RunID        string           `json:"run_id"`
	StepID       string           `json:"step_id,omitempty"`
	ToolName     string           `json:"tool_name"`
	ArgsJSON     string           `json:"args_json"`
	Status       InvocationStatus `json:"status"`
	ResultJSON   string           `json:"result_json,omitempty"`
	Error        string           `json:"error,omitempty"`
	ArtifactIDs  []string         `json:"artifact_ids,omitempty"`
	ReconcileKey string           `json:"reconcile_key,omitempty"`
	CreatedAt    time.Time        `json:"created_at"`
	UpdatedAt    time.Time        `json:"updated_at"`
}

type Artifact struct {
	ID        string    `json:"id"`
	TaskID    string    `json:"task_id"`
	RunID     string    `json:"run_id"`
	Name      string    `json:"name"`
	Kind      string    `json:"kind"` // file, report, screenshot, command_log, verification
	Path      string    `json:"path"`
	SHA256    string    `json:"sha256"`
	SizeBytes int64     `json:"size_bytes"`
	MimeType  string    `json:"mime_type"`
	Verified  bool      `json:"verified"`
	CreatedAt time.Time `json:"created_at"`
}

type AcceptanceRuleKind string

const (
	RuleFileExists   AcceptanceRuleKind = "file_exists"
	RuleFileContains AcceptanceRuleKind = "file_contains"
	RuleFileSHA256   AcceptanceRuleKind = "file_sha256"
	RuleTestResult   AcceptanceRuleKind = "test_result"
	RuleUnknown      AcceptanceRuleKind = "unknown"
)

type AcceptanceRule struct {
	ID            string             `json:"id,omitempty"`
	TaskID        string             `json:"task_id,omitempty"`
	Index         int                `json:"index"`
	Fingerprint   string             `json:"fingerprint"`
	RawText       string             `json:"raw_text"`
	Kind          AcceptanceRuleKind `json:"kind"`
	TargetPath    string             `json:"target_path,omitempty"`
	ExpectedValue string             `json:"expected_value,omitempty"`
	CreatedAt     time.Time          `json:"created_at,omitempty"`
}

type CriterionSpec struct {
	Index       int    `json:"index"`
	Text        string `json:"text"`
	Fingerprint string `json:"fingerprint"`
}

type CompletionEvidence struct {
	ID                   string    `json:"id"`
	TaskID               string    `json:"task_id"`
	RunID                string    `json:"run_id"`
	CriterionFingerprint string    `json:"criterion_fingerprint"`
	CriterionText        string    `json:"criterion_text"`
	ArtifactID           string    `json:"artifact_id"`
	ArtifactPath         string    `json:"artifact_path"`
	ArtifactSHA256       string    `json:"artifact_sha256"`
	EvidenceKind         string    `json:"evidence_kind"`
	CreatedAt            time.Time `json:"created_at"`
}

type Event struct {
	Seq         int64           `json:"seq"`
	SessionID   string          `json:"session_id,omitempty"`
	TaskID      string          `json:"task_id,omitempty"`
	RunID       string          `json:"run_id,omitempty"`
	Type        string          `json:"type"`
	PayloadJSON json.RawMessage `json:"payload"`
	CreatedAt   time.Time       `json:"created_at"`
}

type Message struct {
	ID            string    `json:"id"`
	SessionID     string    `json:"session_id"`
	TaskID        string    `json:"task_id,omitempty"`
	Role          string    `json:"role"` // system, user, assistant, tool
	Content       string    `json:"content"`
	ToolCallsJSON string    `json:"tool_calls_json,omitempty"`
	ToolCallID    string    `json:"tool_call_id,omitempty"`
	ToolName      string    `json:"tool_name,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
}

type ProviderConfig struct {
	Name             string            `json:"name"`
	Protocol         string            `json:"protocol,omitempty"`
	ResolvedProtocol string            `json:"resolved_protocol,omitempty"`
	BaseURL          string            `json:"base_url"`
	Origin           string            `json:"origin,omitempty"`
	Model            string            `json:"model"`
	ReasoningEffort  string            `json:"reasoning_effort,omitempty"`
	APIKey           string            `json:"api_key,omitempty"`
	HasKey           bool              `json:"has_key"`
	CredentialSource string            `json:"credential_source,omitempty"`
	EnvKeyConflict   bool              `json:"env_key_conflict,omitempty"`
	FieldSources     map[string]string `json:"field_sources,omitempty"`
	LockedFields     []string          `json:"locked_fields,omitempty"`
}

type AgentPersona struct {
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	Identity        string    `json:"identity"`
	Background      string    `json:"background"`
	SpeakingStyle   string    `json:"speaking_style"`
	Relationship    string    `json:"relationship"`
	CurrentScene    string    `json:"current_scene"`
	Preferences     string    `json:"preferences"`
	ExampleDialogue string    `json:"example_dialogue"`
	Active          bool      `json:"active"`
	UpdatedAt       time.Time `json:"updated_at"`
}

type Memory struct {
	ID           string    `json:"id"`
	Category     string    `json:"category"`
	Scope        string    `json:"scope"`
	Key          string    `json:"key"`
	Content      string    `json:"content"`
	Source       string    `json:"source,omitempty"`
	Version      int       `json:"version"`
	SupersededBy string    `json:"superseded_by,omitempty"`
	Deleted      bool      `json:"deleted"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// MemoryMigrationRecord records an explicit owner-confirmed migration of a quarantined
// legacy memory into a verified session, retaining original source/content for audit
// and allowing correction/reassignment if migrated to the wrong session.
type MemoryMigrationRecord struct {
	ID                    string    `json:"id"`
	SourceMemoryID        string    `json:"source_memory_id"`
	SourceScope           string    `json:"source_scope"`
	SourceKey             string    `json:"source_key"`
	SourceCategory        string    `json:"source_category"`
	SourceContent         string    `json:"source_content"`
	OriginalSource        string    `json:"original_source,omitempty"`
	TargetMemoryID        string    `json:"target_memory_id"`
	TargetSessionID       string    `json:"target_session_id"`
	TargetScope           string    `json:"target_scope"`
	ConflictResolution    string    `json:"conflict_resolution"`
	SupersededMemoryIDs   []string  `json:"superseded_memory_ids,omitempty"`
	RevertedByMigrationID string    `json:"reverted_by_migration_id,omitempty"`
	CreatedAt             time.Time `json:"created_at"`
}

type SkillSummary struct {
	Name         string    `json:"name"`
	Description  string    `json:"description"`
	Version      int       `json:"version"`
	Enabled      bool      `json:"enabled"`
	FailureCount int       `json:"failure_count"`
	SourcePath   string    `json:"source_path,omitempty"`
	UpdatedAt    time.Time `json:"updated_at"`
}

type Skill struct {
	Name         string    `json:"name"`
	Description  string    `json:"description"`
	Version      int       `json:"version"`
	Enabled      bool      `json:"enabled"`
	FailureCount int       `json:"failure_count"`
	SourcePath   string    `json:"source_path,omitempty"`
	BodyMarkdown string    `json:"body_markdown"`
	PreviousBody string    `json:"previous_body,omitempty"`
	UpdatedAt    time.Time `json:"updated_at"`
}

type MCPServerConfig struct {
	Name           string            `json:"name"`
	Command        string            `json:"command"`
	Args           []string          `json:"args,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	WorkDir        string            `json:"work_dir,omitempty"`
	Enabled        bool              `json:"enabled"`
	TimeoutSec     int               `json:"timeout_sec,omitempty"`
	MaxOutputBytes int               `json:"max_output_bytes,omitempty"`
}

type CatchupPolicy string

const (
	CatchupSkip    CatchupPolicy = "skip"
	CatchupRunOnce CatchupPolicy = "run_once"
)

type Schedule struct {
	ID                 string        `json:"id"`
	SessionID          string        `json:"session_id"`
	Title              string        `json:"title"`
	CronExpr           string        `json:"cron_expr"`
	Goal               string        `json:"goal"`
	Constraints        string        `json:"constraints,omitempty"`
	AcceptanceCriteria string        `json:"acceptance_criteria,omitempty"`
	Enabled            bool          `json:"enabled"`
	CatchupPolicy      CatchupPolicy `json:"catchup_policy"`
	LastRunAt          *time.Time    `json:"last_run_at,omitempty"`
	NextRunAt          *time.Time    `json:"next_run_at,omitempty"`
	LastTaskID         string        `json:"last_task_id,omitempty"`
	CreatedAt          time.Time     `json:"created_at"`
	UpdatedAt          time.Time     `json:"updated_at"`
}

type ToolApprovalStatus string

const (
	ToolApprovalPending   ToolApprovalStatus = "pending"
	ToolApprovalApproved  ToolApprovalStatus = "approved"
	ToolApprovalRejected  ToolApprovalStatus = "rejected"
	ToolApprovalExpired   ToolApprovalStatus = "expired"
	ToolApprovalCancelled ToolApprovalStatus = "cancelled"
	ToolApprovalConsumed  ToolApprovalStatus = "consumed"
)

type ToolApproval struct {
	ID           string             `json:"id"`
	SessionID    string             `json:"session_id"`
	TaskID       string             `json:"task_id"`
	RunID        string             `json:"run_id"`
	StepID       string             `json:"step_id,omitempty"`
	ActionID     string             `json:"action_id"`
	ToolName     string             `json:"tool_name"`
	ArgsSHA256   string             `json:"args_sha256"`
	ArgsSummary  string             `json:"args_summary"`
	TaskTitle    string             `json:"task_title,omitempty"`
	RiskScore    int                `json:"risk_score"`
	ReviewReason string             `json:"review_reason"`
	ReviewModel  string             `json:"review_model,omitempty"`
	Status       ToolApprovalStatus `json:"status"`
	DecisionNote string             `json:"decision_note,omitempty"`
	ExpiresAt    time.Time          `json:"expires_at"`
	DecidedAt    *time.Time         `json:"decided_at,omitempty"`
	ConsumedAt   *time.Time         `json:"consumed_at,omitempty"`
	CreatedAt    time.Time          `json:"created_at"`
	UpdatedAt    time.Time          `json:"updated_at"`
}

type ToolReviewStatus struct {
	Mode       string `json:"mode"`
	Configured bool   `json:"configured"`
	Model      string `json:"model,omitempty"`
	Endpoint   string `json:"endpoint"`
	Bypass     bool   `json:"bypass"`
	Error      string `json:"error,omitempty"`
}
