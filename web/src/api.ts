import type {
  AuthStatusResponse,
  CatchupPolicy,
  ProviderConfig,
  Schedule,
  SnapshotResponse,
  Task,
  TaskDetailResponse,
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

export interface CreateTaskPayload {
  session_id: string;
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
  base_url: string;
  model: string;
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

export function artifactContentUrl(artifactId: string): string {
  return `/api/artifacts/${encodeURIComponent(artifactId)}/content`;
}

export function makeIdempotencyKey(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return crypto.randomUUID();
  }
  return `req_${Date.now()}_${Math.random().toString(36).slice(2, 10)}`;
}
