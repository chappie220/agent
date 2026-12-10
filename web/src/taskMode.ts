export type WebTaskMode = 'conversation' | 'execution';

export const DEFAULT_WEB_TASK_MODE: WebTaskMode = 'conversation';

export interface WebTaskDraft {
  sessionId: string;
  mode: WebTaskMode;
  goal: string;
  acceptanceCriteria?: string;
  constraints?: string;
  idempotencyKey: string;
}

export interface WebCreateTaskBody {
  session_id: string;
  mode: WebTaskMode;
  goal: string;
  acceptance_criteria?: string;
  constraints?: string;
  idempotency_key: string;
}

// buildWebCreateTaskPayload ensures ordinary web messages stay in conversation mode
// unless execution mode is explicitly chosen; execution-only fields are omitted in conversation mode.
export function buildWebCreateTaskPayload(draft: WebTaskDraft): WebCreateTaskBody {
  const mode: WebTaskMode = draft.mode === 'execution' ? 'execution' : 'conversation';
  const payload: WebCreateTaskBody = {
    session_id: draft.sessionId || 'default',
    mode,
    goal: draft.goal.trim(),
    idempotency_key: draft.idempotencyKey,
  };
  if (mode === 'execution') {
    const acc = draft.acceptanceCriteria?.trim();
    const con = draft.constraints?.trim();
    if (acc) payload.acceptance_criteria = acc;
    if (con) payload.constraints = con;
  }
  return payload;
}
