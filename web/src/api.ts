import type {
  AgentPersona,
  AuthStatusResponse,
  CatchupPolicy,
  Memory,
  MemoryMigrationPreview,
  MemoryMigrationRecord,
  Message,
  ProviderConfig,
  Schedule,
  Skill,
  SkillSummary,
  SnapshotResponse,
  Task,
  TaskDetailResponse,
  TaskMode,
  ToolApproval,
  ToolReviewStatus,
} from './types';

async function request<T>(path: string, init?: RequestInit): Promise<T> {
  const resp = await fetch(path, {
    credentials: 'same-origin',
    headers: {
      'Content-Type': 'application/json',
      ...(init?.headers ?? {}),
    },
    ...init,
  });

  const text = await resp.text();
  let data: unknown = {};
  if (text) {
    try {
      data = JSON.parse(text);
    } catch {
      data = { error: text };
    }
  }

  if (!resp.ok) {
    const errMsg =
      typeof data === 'object' && data !== null && 'error' in data
        ? String((data as { error: unknown }).error)
        : `HTTP ${resp.status}`;
    throw new Error(errMsg);
  }
  return data as T;
}

export function getAuthStatus(): Promise<AuthStatusResponse> {
  return request<AuthStatusResponse>('/api/auth/status');
}

export function pairDevice(pairingCode: string): Promise<{ authenticated: boolean }> {
  return request<{ authenticated: boolean }>('/api/auth/pair', {
    method: 'POST',
    body: JSON.stringify({ pairing_code: pairingCode }),
  });
}

export function logout(): Promise<{ authenticated: boolean }> {
  return request<{ authenticated: boolean }>('/api/auth/logout', {
    method: 'POST',
  });
}

export function getSnapshot(sessionId = 'default'): Promise<SnapshotResponse> {
  const q = new URLSearchParams({ session_id: sessionId });
  return request<SnapshotResponse>(`/api/snapshot?${q.toString()}`);
}

export interface MessageHistoryPage {
  session_id: string;
  messages: Message[];
  has_more: boolean;
  next_before?: { created_at: string; id: string } | null;
  next_after?: { created_at: string; id: string } | null;
}

export function getMessageHistory(
  sessionId = 'default',
  limit = 100,
  before?: { created_at: string; id: string },
): Promise<MessageHistoryPage> {
  const params = new URLSearchParams({ session_id: sessionId, limit: String(limit) });
  if (before) {
    params.set('before_created_at', before.created_at);
    params.set('before_id', before.id);
  }
  return request<MessageHistoryPage>(`/api/messages?${params.toString()}`);
}

export function getMessageHistoryAfter(
  sessionId = 'default',
  limit = 100,
  after: { created_at: string; id: string },
): Promise<MessageHistoryPage> {
  const params = new URLSearchParams({
    session_id: sessionId,
    limit: String(limit),
    after_created_at: after.created_at,
    after_id: after.id,
  });
  return request<MessageHistoryPage>(`/api/messages?${params.toString()}`);
}

export interface CreateTaskPayload {
  session_id: string;
  mode?: TaskMode;
  goal: string;
  constraints?: string;
  acceptance_criteria?: string;
  idempotency_key: string;
}

export function createTask(
  payload: CreateTaskPayload,
): Promise<{ task: Task; duplicate: boolean }> {
  return request<{ task: Task; duplicate: boolean }>('/api/tasks', {
    method: 'POST',
    body: JSON.stringify(payload),
  });
}

export function getTaskDetail(taskId: string): Promise<TaskDetailResponse> {
  return request<TaskDetailResponse>(`/api/tasks/${encodeURIComponent(taskId)}`);
}

export function controlTask(
  taskId: string,
  action: 'pause' | 'resume' | 'cancel' | 'steer',
  instruction = '',
): Promise<{ task: Task }> {
  return request<{ task: Task }>(`/api/tasks/${encodeURIComponent(taskId)}/control`, {
    method: 'POST',
    body: JSON.stringify({ action, instruction }),
  });
}

export interface UpdateProviderPayload {
  name?: string;
  protocol?: string;
  base_url: string;
  model: string;
  reasoning_effort?: string;
  api_key?: string;
  clear_key?: boolean;
}

export function updateProvider(
  payload: UpdateProviderPayload,
): Promise<{ provider: ProviderConfig }> {
  return request<{ provider: ProviderConfig }>('/api/settings/provider', {
    method: 'PUT',
    body: JSON.stringify(payload),
  });
}

export interface CreateSchedulePayload {
  session_id: string;
  title?: string;
  cron_expr: string;
  goal: string;
  constraints?: string;
  acceptance_criteria?: string;
  enabled?: boolean;
  catchup_policy: CatchupPolicy;
}

export interface UpdateSchedulePayload {
  title?: string;
  cron_expr?: string;
  goal?: string;
  constraints?: string;
  acceptance_criteria?: string;
  enabled?: boolean;
  catchup_policy?: CatchupPolicy;
}

export function createSchedule(
  payload: CreateSchedulePayload,
): Promise<{ schedule: Schedule }> {
  return request<{ schedule: Schedule }>('/api/schedules', {
    method: 'POST',
    body: JSON.stringify(payload),
  });
}

export function updateSchedule(
  scheduleId: string,
  payload: UpdateSchedulePayload,
): Promise<{ schedule: Schedule }> {
  return request<{ schedule: Schedule }>(`/api/schedules/${encodeURIComponent(scheduleId)}`, {
    method: 'PATCH',
    body: JSON.stringify(payload),
  });
}

export function deleteSchedule(
  scheduleId: string,
): Promise<{ deleted: boolean; id: string }> {
  return request<{ deleted: boolean; id: string }>(
    `/api/schedules/${encodeURIComponent(scheduleId)}`,
    {
      method: 'DELETE',
    },
  );
}

// --- Personas ---

export interface SavePersonaPayload {
  name: string;
  identity: string;
  background: string;
  speaking_style: string;
  relationship: string;
  current_scene: string;
  preferences: string;
  example_dialogue: string;
  active?: boolean;
}

export function listPersonas(): Promise<{ personas: AgentPersona[] }> {
  return request<{ personas: AgentPersona[] }>('/api/personas');
}

export function createPersona(payload: SavePersonaPayload): Promise<{ persona: AgentPersona }> {
  return request<{ persona: AgentPersona }>('/api/personas', {
    method: 'POST',
    body: JSON.stringify(payload),
  });
}

export function updatePersona(
  personaId: string,
  payload: Partial<SavePersonaPayload>,
): Promise<{ persona: AgentPersona }> {
  return request<{ persona: AgentPersona }>(`/api/personas/${encodeURIComponent(personaId)}`, {
    method: 'PUT',
    body: JSON.stringify(payload),
  });
}

export function activatePersona(personaId: string): Promise<{ persona: AgentPersona }> {
  return request<{ persona: AgentPersona }>(
    `/api/personas/${encodeURIComponent(personaId)}/activate`,
    { method: 'POST' },
  );
}

export function deletePersona(personaId: string): Promise<{ deleted: boolean; id: string }> {
  return request<{ deleted: boolean; id: string }>(
    `/api/personas/${encodeURIComponent(personaId)}`,
    { method: 'DELETE' },
  );
}

export async function exportPersonasText(): Promise<string> {
  const resp = await fetch('/api/personas/export', { credentials: 'same-origin' });
  const text = await resp.text();
  if (!resp.ok) {
    throw new Error(text || `HTTP ${resp.status}`);
  }
  return text;
}

export function importPersonasText(
  jsonText: string,
): Promise<{ imported: number; personas: AgentPersona[] }> {
  return request<{ imported: number; personas: AgentPersona[] }>('/api/personas/import', {
    method: 'POST',
    body: jsonText,
  });
}

// --- Memories ---

export interface CreateMemoryPayload {
  session_id?: string;
  category?: string;
  scope?: string;
  key?: string;
  content: string;
  source?: string;
  replace_existing_key?: boolean;
}

export function listOrSearchMemories(params: {
  session_id?: string;
  q?: string;
  category?: string;
  scope?: string;
  limit?: number;
  offset?: number;
  include_quarantined?: boolean;
}): Promise<{ memories: Memory[]; total?: number; has_more?: boolean; limit?: number; offset?: number }> {
  const sp = new URLSearchParams();
  if (params.include_quarantined) {
    sp.set('include_quarantined', 'true');
    if (typeof params.offset === 'number' && params.offset > 0) {
      sp.set('offset', String(params.offset));
    }
  } else {
    if (params.session_id) sp.set('session_id', params.session_id);
    if (params.q) sp.set('q', params.q);
    if (params.category) sp.set('category', params.category);
    if (params.scope) sp.set('scope', params.scope);
  }
  if (params.limit) sp.set('limit', String(params.limit));
  const qs = sp.toString();
  return request<{ memories: Memory[]; total?: number; has_more?: boolean; limit?: number; offset?: number }>(
    `/api/memories${qs ? `?${qs}` : ''}`,
  );
}

export function createMemory(payload: CreateMemoryPayload): Promise<{ memory: Memory }> {
  return request<{ memory: Memory }>('/api/memories', {
    method: 'POST',
    body: JSON.stringify(payload),
  });
}

export function correctMemory(
  memoryId: string,
  content: string,
  source?: string,
): Promise<{ memory: Memory }> {
  return request<{ memory: Memory }>(`/api/memories/${encodeURIComponent(memoryId)}/correct`, {
    method: 'POST',
    body: JSON.stringify({ content, source }),
  });
}

export function previewQuarantinedMemoryMigration(
  memoryId: string,
  targetSessionID: string,
): Promise<MemoryMigrationPreview> {
  const sp = new URLSearchParams({ target_session_id: targetSessionID });
  return request<MemoryMigrationPreview>(
    `/api/memories/${encodeURIComponent(memoryId)}/migrate/preview?${sp.toString()}`,
  );
}

export function migrateQuarantinedMemory(
  memoryId: string,
  targetSessionID: string,
  confirm: boolean,
  conflictResolution?: 'keep' | 'replace' | 'merge',
  mergedContent?: string,
  previewVersion?: string,
): Promise<{ memory: Memory; migration: MemoryMigrationRecord }> {
  return request<{ memory: Memory; migration: MemoryMigrationRecord }>(
    `/api/memories/${encodeURIComponent(memoryId)}/migrate`,
    {
      method: 'POST',
      body: JSON.stringify({
        target_session_id: targetSessionID,
        confirm,
        conflict_resolution: conflictResolution || undefined,
        merged_content: mergedContent || undefined,
        preview_version: previewVersion,
      }),
    },
  );
}

export function listMemoryMigrations(
  limit = 20,
  offset = 0,
): Promise<{ migrations: MemoryMigrationRecord[]; total: number; has_more: boolean }> {
  const sp = new URLSearchParams({ limit: String(limit), offset: String(offset) });
  return request<{ migrations: MemoryMigrationRecord[]; total: number; has_more: boolean }>(
    `/api/memories/migrations?${sp.toString()}`,
  );
}

export function correctMemoryMigration(
  migrationId: string,
  payload: {
    action: 'undo' | 'reassign';
    confirm: boolean;
    target_session_id?: string;
    conflict_resolution?: 'keep' | 'replace' | 'merge';
    merged_content?: string;
  },
): Promise<{ migration: MemoryMigrationRecord; memory: Memory }> {
  return request<{ migration: MemoryMigrationRecord; memory: Memory }>(
    `/api/memories/migrations/${encodeURIComponent(migrationId)}/correct`,
    {
      method: 'POST',
      body: JSON.stringify(payload),
    },
  );
}

export function deleteMemory(memoryId: string): Promise<{ deleted: boolean; id: string }> {
  return request<{ deleted: boolean; id: string }>(
    `/api/memories/${encodeURIComponent(memoryId)}`,
    { method: 'DELETE' },
  );
}

// --- Skills ---

export interface CreateSkillPayload {
  name: string;
  description: string;
  enabled?: boolean;
  body_markdown: string;
}

export interface UpdateSkillPayload {
  description?: string;
  enabled?: boolean;
  body_markdown?: string;
  reset_failures?: boolean;
}

export function listSkills(): Promise<{ skills: SkillSummary[] }> {
  return request<{ skills: SkillSummary[] }>('/api/skills');
}

export function getSkill(name: string): Promise<{ skill: Skill }> {
  return request<{ skill: Skill }>(`/api/skills/${encodeURIComponent(name)}`);
}

export function createSkill(payload: CreateSkillPayload): Promise<{ skill: Skill }> {
  return request<{ skill: Skill }>('/api/skills', {
    method: 'POST',
    body: JSON.stringify(payload),
  });
}

export function updateSkill(name: string, payload: UpdateSkillPayload): Promise<{ skill: Skill }> {
  return request<{ skill: Skill }>(`/api/skills/${encodeURIComponent(name)}`, {
    method: 'PATCH',
    body: JSON.stringify(payload),
  });
}

export function rollbackSkill(name: string): Promise<{ skill: Skill }> {
  return request<{ skill: Skill }>(`/api/skills/${encodeURIComponent(name)}/rollback`, {
    method: 'POST',
  });
}

export function syncSkills(): Promise<{ skills: SkillSummary[] }> {
  return request<{ skills: SkillSummary[] }>('/api/skills/sync', {
    method: 'POST',
  });
}

export function deleteSkill(name: string): Promise<{ deleted: boolean; name: string }> {
  return request<{ deleted: boolean; name: string }>(`/api/skills/${encodeURIComponent(name)}`, {
    method: 'DELETE',
  });
}

// --- Tool Approvals ---

export function listApprovals(params?: {
  status?: string;
  task_id?: string;
}): Promise<{ approvals: ToolApproval[]; tool_review: ToolReviewStatus }> {
  const sp = new URLSearchParams();
  if (params?.status) sp.set('status', params.status);
  if (params?.task_id) sp.set('task_id', params.task_id);
  const qs = sp.toString();
  return request<{ approvals: ToolApproval[]; tool_review: ToolReviewStatus }>(
    `/api/approvals${qs ? `?${qs}` : ''}`,
  );
}

export function approveToolApproval(
  approvalId: string,
  note = '',
): Promise<{ approval: ToolApproval }> {
  return request<{ approval: ToolApproval }>(
    `/api/approvals/${encodeURIComponent(approvalId)}/approve`,
    {
      method: 'POST',
      body: JSON.stringify({ note }),
    },
  );
}

export function rejectToolApproval(
  approvalId: string,
  note = '',
): Promise<{ approval: ToolApproval }> {
  return request<{ approval: ToolApproval }>(
    `/api/approvals/${encodeURIComponent(approvalId)}/reject`,
    {
      method: 'POST',
      body: JSON.stringify({ note }),
    },
  );
}

export function artifactContentUrl(artifactId: string): string {
  return `/api/artifacts/${encodeURIComponent(artifactId)}/content`;
}

export function makeIdempotencyKey(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return crypto.randomUUID();
  }
  return `req_${Date.now()}_${Math.random().toString(36).slice(2, 10)}`;
}
