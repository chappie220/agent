import { useCallback, useEffect, useRef, useState } from 'react';
import type { FormEvent } from 'react';
import {
  approveToolApproval,
  artifactContentUrl,
  controlTask,
  createSchedule,
  createTask,
  deleteSchedule,
  getAuthStatus,
  getMessageHistory,
  getMessageHistoryAfter,
  getSnapshot,
  getTaskDetail,
  logout,
  makeIdempotencyKey,
  pairDevice,
  rejectToolApproval,
  updateProvider,
  updateSchedule,
} from './api';
import type {
  AgentPersona,
  CatchupPolicy,
  Memory,
  Message,
  ProviderConfig,
  Schedule,
  ServerEvent,
  Session,
  SkillSummary,
  Task,
  TaskDetailResponse,
  TaskMode,
  ToolApproval,
  ToolReviewStatus,
} from './types';
import { PersonaPanel } from './PersonaPanel';
import { MemoriesPanel } from './MemoriesPanel';
import { SkillsPanel } from './SkillsPanel';
import { DEFAULT_WEB_TASK_MODE, buildWebCreateTaskPayload } from './taskMode';
import {
  HISTORY_PAGE_LIMIT,
  MAX_DOM_MESSAGES,
  applyReconciledMessages,
  prependOlderPage,
  reconcileMessagesOnReconnect,
} from './messageHistory';

type TopView = 'workspace' | 'persona' | 'memories' | 'skills' | 'schedules' | 'settings';
type MobilePane = 'chat' | 'inspector';

export function App() {
  const [appName, setAppName] = useState('new-agent');
  const [authChecked, setAuthChecked] = useState(false);
  const [authenticated, setAuthenticated] = useState(false);
  const [pairingCode, setPairingCode] = useState('');
  const [pairError, setPairError] = useState('');

  const [view, setView] = useState<TopView>('workspace');
  const [mobilePane, setMobilePane] = useState<MobilePane>('chat');
  const [sseState, setSseState] = useState<'connecting' | 'live' | 'reconnecting'>('connecting');
  const [latestSeq, setLatestSeq] = useState(0);
  const latestSeqRef = useRef(0);

  const [sessions, setSessions] = useState<Session[]>([]);
  const [tasks, setTasks] = useState<Task[]>([]);
  const [messages, setMessages] = useState<Message[]>([]);
  const messagesRef = useRef<Message[]>([]);
  const [hasOlderMessages, setHasOlderMessages] = useState(false);
  const hasOlderMessagesRef = useRef(false);
  const [hasNewerMessages, setHasNewerMessages] = useState(false);
  const hasNewerMessagesRef = useRef(false);
  const messageWindowEpochRef = useRef(0);
  const [loadingOlderMessages, setLoadingOlderMessages] = useState(false);
  const [schedules, setSchedules] = useState<Schedule[]>([]);
  const [personas, setPersonas] = useState<AgentPersona[]>([]);
  const [activePersona, setActivePersona] = useState<AgentPersona | null>(null);
  const [memories, setMemories] = useState<Memory[]>([]);
  const [skills, setSkills] = useState<SkillSummary[]>([]);
  const [pendingApprovals, setPendingApprovals] = useState<ToolApproval[]>([]);
  const [toolReview, setToolReview] = useState<ToolReviewStatus | null>(null);
  const [approvalBusyId, setApprovalBusyId] = useState('');
  const [nowMs, setNowMs] = useState(() => Date.now());
  const [selectedTaskId, setSelectedTaskId] = useState<string>('');
  const selectedTaskIdRef = useRef<string>('');
  const [taskDetail, setTaskDetail] = useState<TaskDetailResponse | null>(null);
  const [bannerError, setBannerError] = useState('');

  // Schedule form state
  const [schedTitle, setSchedTitle] = useState('');
  const [schedCron, setSchedCron] = useState('*/15 * * * *');
  const [schedGoal, setSchedGoal] = useState('');
  const [schedAcceptance, setSchedAcceptance] = useState('');
  const [schedPolicy, setSchedPolicy] = useState<CatchupPolicy>('skip');
  const [schedBusy, setSchedBusy] = useState(false);

  // New goal / conversation form state (defaults to conversation; execution requires explicit selection)
  const [taskMode, setTaskMode] = useState<TaskMode>(DEFAULT_WEB_TASK_MODE);
  const [goal, setGoal] = useState('');
  const [acceptance, setAcceptance] = useState('');
  const [constraints, setConstraints] = useState('');
  const [submitting, setSubmitting] = useState(false);
  const pendingIdemKeyRef = useRef<string>(makeIdempotencyKey());

  // Task steer input
  const [steerText, setSteerText] = useState('');
  const [controlBusy, setControlBusy] = useState(false);

  // Provider settings state
  const [provider, setProvider] = useState<ProviderConfig>({
    name: 'openai-compatible',
    protocol: 'auto',
    base_url: 'https://api.openai.com/v1',
    model: 'gpt-6-luna',
    has_key: false,
  });
  const [provName, setProvName] = useState('');
  const [provProtocol, setProvProtocol] = useState('auto');
  const [provBaseUrl, setProvBaseUrl] = useState('');
  const [provModel, setProvModel] = useState('');
  const [provReasoningEffort, setProvReasoningEffort] = useState('');
  const [provApiKey, setProvApiKey] = useState('');
  const [provSavedMsg, setProvSavedMsg] = useState('');

  const refreshTaskDetail = useCallback(async (taskId: string) => {
    if (!taskId) {
      setTaskDetail(null);
      return;
    }
    try {
      const detail = await getTaskDetail(taskId);
      setTaskDetail(detail);
    } catch (err) {
      setBannerError(err instanceof Error ? err.message : 'Failed to load task detail');
    }
  }, []);

  const refreshSnapshot = useCallback(async () => {
    try {
      const startEpoch = messageWindowEpochRef.current;
      const [snap, reconciled] = await Promise.all([
        getSnapshot('default'),
        reconcileMessagesOnReconnect({
          current: messagesRef.current,
          hasOlder: hasOlderMessagesRef.current,
          hasNewer: hasNewerMessagesRef.current,
          fetchAfter: (cursor, limit) => getMessageHistoryAfter('default', limit, cursor),
          fetchLatest: (limit) => getMessageHistory('default', limit),
          pageLimit: HISTORY_PAGE_LIMIT,
          maxWindow: MAX_DOM_MESSAGES,
        }),
      ]);
      setAppName(snap.app_name || 'new-agent');
      setLatestSeq(snap.latest_seq);
      latestSeqRef.current = snap.latest_seq;
      setSessions(snap.sessions ?? []);
      setTasks(snap.tasks);
      const nextWindow = applyReconciledMessages(
        messagesRef.current,
        hasOlderMessagesRef.current,
        hasNewerMessagesRef.current,
        reconciled,
        messageWindowEpochRef.current === startEpoch,
        MAX_DOM_MESSAGES,
      );
      messagesRef.current = nextWindow.messages;
      hasOlderMessagesRef.current = nextWindow.hasOlder;
      hasNewerMessagesRef.current = nextWindow.hasNewer;
      setMessages(nextWindow.messages);
      setHasOlderMessages(nextWindow.hasOlder);
      setHasNewerMessages(nextWindow.hasNewer);
      setSchedules(snap.schedules ?? []);
      setPersonas(snap.personas ?? []);
      setActivePersona(snap.active_persona ?? null);
      setMemories(snap.memories ?? []);
      setSkills(snap.skills ?? []);
      setPendingApprovals(snap.pending_approvals ?? []);
      setToolReview(snap.tool_review ?? null);
      setProvider(snap.provider);
      setProvName((prev) => (prev === '' ? snap.provider.name : prev));
      setProvProtocol((prev) => (prev === 'auto' && snap.provider.protocol ? snap.provider.protocol : prev));
      setProvBaseUrl((prev) => (prev === '' ? snap.provider.base_url : prev));
      setProvModel((prev) => (prev === '' ? snap.provider.model : prev));
      setProvReasoningEffort((prev) => (prev === '' && snap.provider.reasoning_effort ? snap.provider.reasoning_effort : prev));
      setSelectedTaskId((prev) => {
        if (prev && snap.tasks.some((t) => t.id === prev)) {
          return prev;
        }
        return snap.tasks[0]?.id ?? '';
      });
      setBannerError('');
    } catch (err) {
      setBannerError(err instanceof Error ? err.message : 'Failed to fetch snapshot');
    }
  }, []);

  useEffect(() => {
    let cancelled = false;
    getAuthStatus()
      .then((res) => {
        if (cancelled) return;
        setAppName(res.app_name || 'new-agent');
        setAuthenticated(res.authenticated);
        setAuthChecked(true);
      })
      .catch(() => {
        if (!cancelled) {
          setAuthChecked(true);
        }
      });
    return () => {
      cancelled = true;
    };
  }, []);

  useEffect(() => {
    if (!authenticated) return;
    void refreshSnapshot();
  }, [authenticated, refreshSnapshot]);

  useEffect(() => {
    selectedTaskIdRef.current = selectedTaskId;
    if (!authenticated || !selectedTaskId) {
      setTaskDetail(null);
      return;
    }
    void refreshTaskDetail(selectedTaskId);
  }, [authenticated, selectedTaskId, refreshTaskDetail]);

  useEffect(() => {
    if (!authenticated || pendingApprovals.length === 0) return;
    setNowMs(Date.now());
    const id = window.setInterval(() => {
      setNowMs(Date.now());
    }, 1000);
    return () => {
      window.clearInterval(id);
    };
  }, [authenticated, pendingApprovals.length]);

  // Live SSE subscription with reconnect & snapshot sync
  useEffect(() => {
    if (!authenticated) return;

    let es: EventSource | null = null;
    let closed = false;
    let refreshTimer: number | null = null;

    const scheduleSync = () => {
      if (refreshTimer !== null) return;
      refreshTimer = window.setTimeout(() => {
        refreshTimer = null;
        void refreshSnapshot();
        const curTaskId = selectedTaskIdRef.current;
        if (curTaskId) {
          void refreshTaskDetail(curTaskId);
        }
      }, 180);
    };

    const connect = () => {
      if (closed) return;
      setSseState('connecting');
      const url = `/api/events?after_seq=${latestSeqRef.current}`;
      es = new EventSource(url, { withCredentials: true });

      let hadDisconnect = false;
      es.onopen = () => {
        setSseState('live');
        if (hadDisconnect) {
          hadDisconnect = false;
          scheduleSync();
        }
      };

      const handleEvent: EventListener = (rawEv) => {
        const ev = rawEv as MessageEvent<string>;
        try {
          const parsed = JSON.parse(ev.data) as ServerEvent;
          if (parsed.seq > latestSeqRef.current) {
            latestSeqRef.current = parsed.seq;
            setLatestSeq(parsed.seq);
          }
        } catch {
          // Ignore malformed event payloads; snapshot resync keeps state consistent.
        }
        scheduleSync();
      };

      const eventTypes = [
        'task.created',
        'task.updated',
        'task.control',
        'task.recovered',
        'task.woken',
        'subtask.waiting',
        'subtask.finished',
        'run.started',
        'step.recorded',
        'artifact.created',
        'evidence.recorded',
        'message.appended',
        'schedule.created',
        'schedule.updated',
        'schedule.deleted',
        'schedule.triggered',
        'schedule.skipped',
        'persona.created',
        'persona.updated',
        'persona.activated',
        'persona.deleted',
        'persona.imported',
        'memory.created',
        'memory.corrected',
        'memory.deleted',
        'memory.legacy_migrated',
        'memory.legacy_migration_reverted',
        'skill.created',
        'skill.updated',
        'skill.deleted',
        'skill.rolled_back',
        'skill.failed',
        'skill.synced',
        'mcp.tool_called',
        'browser.interacted',
        'tool.review',
        'tool.approval.requested',
        'tool.approval.decided',
        'tool.approval.expired',
        'tool.approval.cancelled',
        'tool.approval.consumed',
      ];
      for (const et of eventTypes) {
        es.addEventListener(et, handleEvent);
      }

      es.onerror = () => {
        hadDisconnect = true;
        setSseState('reconnecting');
      };
    };

    connect();

    return () => {
      closed = true;
      if (refreshTimer !== null) {
        window.clearTimeout(refreshTimer);
      }
      if (es) {
        es.close();
      }
    };
  }, [authenticated, refreshSnapshot, refreshTaskDetail]);

  const handlePairSubmit = async (e: FormEvent) => {
    e.preventDefault();
    setPairError('');
    try {
      await pairDevice(pairingCode);
      setPairingCode('');
      setAuthenticated(true);
    } catch (err) {
      setPairError(err instanceof Error ? err.message : 'Pairing failed');
    }
  };

  const handleCreateTask = async (e: FormEvent) => {
    e.preventDefault();
    if (!goal.trim() || submitting) return;
    setSubmitting(true);
    setBannerError('');
    try {
      const res = await createTask(
        buildWebCreateTaskPayload({
          sessionId: 'default',
          mode: taskMode,
          goal,
          acceptanceCriteria: acceptance,
          constraints,
          idempotencyKey: pendingIdemKeyRef.current,
        }),
      );
      pendingIdemKeyRef.current = makeIdempotencyKey();
      setGoal('');
      setAcceptance('');
      setConstraints('');
      setSelectedTaskId(res.task.id);
      setMobilePane('inspector');
      await refreshSnapshot();
      await refreshTaskDetail(res.task.id);
    } catch (err) {
      setBannerError(err instanceof Error ? err.message : 'Failed to create task');
    } finally {
      setSubmitting(false);
    }
  };

  const handleControl = async (
    action: 'pause' | 'resume' | 'cancel' | 'steer',
    instruction = '',
  ) => {
    if (!selectedTaskId || controlBusy) return;
    setControlBusy(true);
    setBannerError('');
    try {
      await controlTask(selectedTaskId, action, instruction);
      if (action === 'steer') {
        setSteerText('');
      }
      await refreshSnapshot();
      await refreshTaskDetail(selectedTaskId);
    } catch (err) {
      setBannerError(err instanceof Error ? err.message : `Control action ${action} failed`);
    } finally {
      setControlBusy(false);
    }
  };

  const lockedSet = new Set(provider.locked_fields ?? []);
  const isFieldLocked = (field: string) => lockedSet.has(field);
  const fieldSourceLabel = (field: string) => {
    const src = provider.field_sources?.[field];
    if (!src) return '';
    return src === 'env' ? 'locked by env' : `source: ${src}`;
  };
  const allProviderFieldsLocked =
    isFieldLocked('name') &&
    isFieldLocked('protocol') &&
    isFieldLocked('base_url') &&
    isFieldLocked('model') &&
    isFieldLocked('reasoning_effort') &&
    isFieldLocked('api_key');

  const handleSaveProvider = async (e: FormEvent) => {
    e.preventDefault();
    setProvSavedMsg('');
    setBannerError('');
    if (allProviderFieldsLocked) {
      setBannerError(
        'All provider settings are locked by server environment variables. Update /etc/new-agent/new-agent.env and restart the service.',
      );
      return;
    }
    try {
      const res = await updateProvider({
        name: isFieldLocked('name') ? undefined : provName.trim() || undefined,
        protocol: isFieldLocked('protocol') ? undefined : provProtocol || undefined,
        base_url: isFieldLocked('base_url') ? provider.base_url : provBaseUrl.trim(),
        model: isFieldLocked('model') ? provider.model : provModel.trim(),
        reasoning_effort: isFieldLocked('reasoning_effort')
          ? undefined
          : provReasoningEffort || undefined,
        api_key: isFieldLocked('api_key') ? undefined : provApiKey.trim() || undefined,
      });
      setProvider(res.provider);
      setProvName(res.provider.name);
      setProvProtocol(res.provider.protocol || 'auto');
      setProvBaseUrl(res.provider.base_url);
      setProvModel(res.provider.model);
      setProvReasoningEffort(res.provider.reasoning_effort || '');
      setProvApiKey('');
      setProvSavedMsg('Provider configuration saved.');
    } catch (err) {
      setBannerError(err instanceof Error ? err.message : 'Failed to save provider config');
    }
  };

  const handleCreateSchedule = async (e: FormEvent) => {
    e.preventDefault();
    if (!schedCron.trim() || !schedGoal.trim() || schedBusy) return;
    setSchedBusy(true);
    setBannerError('');
    try {
      await createSchedule({
        session_id: 'default',
        title: schedTitle.trim() || undefined,
        cron_expr: schedCron.trim(),
        goal: schedGoal.trim(),
        acceptance_criteria: schedAcceptance.trim() || undefined,
        catchup_policy: schedPolicy,
        enabled: true,
      });
      setSchedTitle('');
      setSchedGoal('');
      setSchedAcceptance('');
      await refreshSnapshot();
    } catch (err) {
      setBannerError(err instanceof Error ? err.message : 'Failed to create schedule');
    } finally {
      setSchedBusy(false);
    }
  };

  const handleToggleSchedule = async (sc: Schedule) => {
    if (schedBusy) return;
    setSchedBusy(true);
    setBannerError('');
    try {
      await updateSchedule(sc.id, { enabled: !sc.enabled });
      await refreshSnapshot();
    } catch (err) {
      setBannerError(err instanceof Error ? err.message : 'Failed to update schedule');
    } finally {
      setSchedBusy(false);
    }
  };

  const handleDeleteSchedule = async (scheduleId: string) => {
    if (schedBusy) return;
    setSchedBusy(true);
    setBannerError('');
    try {
      await deleteSchedule(scheduleId);
      await refreshSnapshot();
    } catch (err) {
      setBannerError(err instanceof Error ? err.message : 'Failed to delete schedule');
    } finally {
      setSchedBusy(false);
    }
  };

  const handleApprovalDecision = async (approvalId: string, approve: boolean) => {
    if (approvalBusyId) return;
    setApprovalBusyId(approvalId);
    setBannerError('');
    try {
      if (approve) {
        await approveToolApproval(approvalId);
      } else {
        await rejectToolApproval(approvalId);
      }
      await refreshSnapshot();
      const curTaskId = selectedTaskIdRef.current;
      if (curTaskId) {
        await refreshTaskDetail(curTaskId);
      }
    } catch (err) {
      setBannerError(
        err instanceof Error
          ? err.message
          : `Failed to ${approve ? 'approve' : 'reject'} tool action`,
      );
    } finally {
      setApprovalBusyId('');
    }
  };

  const loadOlderMessages = async () => {
    if (loadingOlderMessages || !hasOlderMessages || messages.length === 0) return;
    const first = messages[0];
    setLoadingOlderMessages(true);
    setBannerError('');
    try {
      const page = await getMessageHistory('default', HISTORY_PAGE_LIMIT, {
        created_at: first.created_at,
        id: first.id,
      });
      messageWindowEpochRef.current += 1;
      const next = prependOlderPage(
        messagesRef.current,
        page.messages,
        page.has_more,
        hasNewerMessagesRef.current,
        MAX_DOM_MESSAGES,
      );
      messagesRef.current = next.messages;
      hasOlderMessagesRef.current = next.hasOlder;
      hasNewerMessagesRef.current = next.hasNewer;
      setMessages(next.messages);
      setHasOlderMessages(next.hasOlder);
      setHasNewerMessages(next.hasNewer);
    } catch (err) {
      setBannerError(err instanceof Error ? err.message : 'Failed to load older messages');
    } finally {
      setLoadingOlderMessages(false);
    }
  };

  const jumpToLatestMessages = async () => {
    setLoadingOlderMessages(true);
    setBannerError('');
    try {
      const latest = await getMessageHistory('default', HISTORY_PAGE_LIMIT);
      messageWindowEpochRef.current += 1;
      messagesRef.current = latest.messages;
      hasOlderMessagesRef.current = latest.has_more;
      hasNewerMessagesRef.current = false;
      setMessages(latest.messages);
      setHasOlderMessages(latest.has_more);
      setHasNewerMessages(false);
    } catch (err) {
      setBannerError(err instanceof Error ? err.message : 'Failed to jump to latest messages');
    } finally {
      setLoadingOlderMessages(false);
    }
  };

  const handleLogout = async () => {
    await logout();
    setAuthenticated(false);
    setSessions([]);
    setTasks([]);
    messagesRef.current = [];
    hasOlderMessagesRef.current = false;
    hasNewerMessagesRef.current = false;
    setMessages([]);
    setHasOlderMessages(false);
    setHasNewerMessages(false);
    setSchedules([]);
    setPersonas([]);
    setActivePersona(null);
    setMemories([]);
    setSkills([]);
    setPendingApprovals([]);
    setToolReview(null);
    setTaskDetail(null);
  };

  if (!authChecked) {
    return (
      <div className="pair-wrap">
        <div className="card">
          <h2>Connecting to {appName}...</h2>
        </div>
      </div>
    );
  }

  if (!authenticated) {
    return (
      <div className="pair-wrap">
        <form className="card" onSubmit={handlePairSubmit}>
          <h2>Pair with {appName}</h2>
          <p className="muted">
            Enter the pairing code configured in{' '}
            <span className="mono">NEW_AGENT_PAIRING_CODE</span> (for example in{' '}
            <span className="mono">/etc/new-agent/new-agent.env</span>) or read from the host{' '}
            <span className="mono">pairing.code</span> (mode 0600) file inside{' '}
            <span className="mono">NEW_AGENT_DATA_DIR</span>. Pairing codes are never printed to
            startup logs.
          </p>
          {pairError && <div className="error-banner">{pairError}</div>}
          <div className="field">
            <label htmlFor="pairing-code">Pairing Code</label>
            <input
              id="pairing-code"
              className="input mono"
              type="password"
              autoComplete="one-time-code"
              value={pairingCode}
              onChange={(e) => setPairingCode(e.target.value)}
              placeholder="Paste pairing code"
              required
            />
          </div>
          <button className="btn btn-primary" type="submit">
            Connect
          </button>
        </form>
      </div>
    );
  }

  const activeTask = taskDetail?.task ?? tasks.find((t) => t.id === selectedTaskId) ?? null;

  return (
    <div className="app-shell">
      <header className="topbar">
        <div className="brand">
          <span>{appName}</span>
          <span className={`status-pill ${sseState === 'live' ? 'live' : 'warn'}`}>
            {sseState === 'live' ? `Live · #${latestSeq}` : sseState}
          </span>
          {activePersona && (
            <span className="status-pill" title="Active persona (tone/style only)">
              Persona: {activePersona.name}
            </span>
          )}
          {toolReview?.bypass && (
            <span
              className="status-pill warn"
              title="Explicit NEW_AGENT_TOOL_REVIEW_MODE=full_access bypass enabled"
            >
              Review: full_access bypass
            </span>
          )}
          {pendingApprovals.length > 0 && (
            <span className="status-pill warn">
              Approvals: {pendingApprovals.length} pending
            </span>
          )}
        </div>
        <div className="nav-actions">
          <button
            type="button"
            className={`btn ${view === 'workspace' ? 'btn-active' : ''}`}
            onClick={() => setView('workspace')}
          >
            Tasks & Chat
          </button>
          <button
            type="button"
            className={`btn ${view === 'persona' ? 'btn-active' : ''}`}
            onClick={() => setView('persona')}
          >
            Persona ({personas.length})
          </button>
          <button
            type="button"
            className={`btn ${view === 'memories' ? 'btn-active' : ''}`}
            onClick={() => setView('memories')}
          >
            Memories ({memories.length})
          </button>
          <button
            type="button"
            className={`btn ${view === 'skills' ? 'btn-active' : ''}`}
            onClick={() => setView('skills')}
          >
            Skills ({skills.length})
          </button>
          <button
            type="button"
            className={`btn ${view === 'schedules' ? 'btn-active' : ''}`}
            onClick={() => setView('schedules')}
          >
            Schedules ({schedules.length})
          </button>
          <button
            type="button"
            className={`btn ${view === 'settings' ? 'btn-active' : ''}`}
            onClick={() => setView('settings')}
          >
            Settings
          </button>
          <button type="button" className="btn" onClick={() => void refreshSnapshot()}>
            Refresh
          </button>
        </div>
      </header>

      {bannerError && (
        <div style={{ padding: '0.75rem 1rem 0' }}>
          <div className="error-banner">{bannerError}</div>
        </div>
      )}

      {pendingApprovals.length > 0 && (
        <section className="approval-strip">
          <div className="card approval-card">
            <div className="task-head">
              <h2>Pending Tool Approvals ({pendingApprovals.length})</h2>
              <span className="muted">
                Risk score &gt; 60 requires human confirmation within 5 minutes (default deny)
              </span>
            </div>
            <div className="task-list">
              {pendingApprovals.map((apr) => {
                const expMs = Date.parse(apr.expires_at);
                const remainSec = Number.isFinite(expMs)
                  ? Math.max(0, Math.ceil((expMs - nowMs) / 1000))
                  : 0;
                const mins = Math.floor(remainSec / 60);
                const secs = remainSec % 60;
                const countdown = `${mins}:${secs.toString().padStart(2, '0')}`;
                return (
                  <div key={apr.id} className="approval-row">
                    <div className="task-head">
                      <span>
                        <strong className="mono">{apr.tool_name}</strong> ·{' '}
                        {apr.task_title || apr.task_id}
                      </span>
                      <span className="badge waiting">
                        Risk estimate: {apr.risk_score}/100 · {countdown} left
                      </span>
                    </div>
                    <div className="muted">
                      Model estimate (not a guarantee): {apr.review_reason}
                    </div>
                    <pre className="mono approval-args">{apr.args_summary}</pre>
                    <div className="muted mono">
                      id={apr.id} · action={apr.action_id} · sha256={apr.args_sha256.slice(0, 12)}
                    </div>
                    <div className="row">
                      <button
                        type="button"
                        className="btn btn-primary"
                        disabled={approvalBusyId === apr.id}
                        onClick={() => void handleApprovalDecision(apr.id, true)}
                      >
                        {approvalBusyId === apr.id
                          ? 'Submitting...'
                          : 'Approve Once (Full Access for This Action)'}
                      </button>
                      <button
                        type="button"
                        className="btn btn-danger"
                        disabled={approvalBusyId === apr.id}
                        onClick={() => void handleApprovalDecision(apr.id, false)}
                      >
                        Reject
                      </button>
                    </div>
                  </div>
                );
              })}
            </div>
          </div>
        </section>
      )}

      {view === 'persona' ? (
        <PersonaPanel
          personas={personas}
          onChanged={refreshSnapshot}
          onError={setBannerError}
        />
      ) : view === 'memories' ? (
        <MemoriesPanel
          sessionId="default"
          sessions={sessions}
          initialMemories={memories}
          onChanged={refreshSnapshot}
          onError={setBannerError}
        />
      ) : view === 'skills' ? (
        <SkillsPanel
          skills={skills}
          onChanged={refreshSnapshot}
          onError={setBannerError}
        />
      ) : view === 'schedules' ? (
        <main className="settings-wrap" style={{ display: 'flex', flexDirection: 'column', gap: '1rem' }}>
          <form className="card" onSubmit={handleCreateSchedule}>
            <h2>New Recurring Schedule</h2>
            <p className="muted">
              Standard 5-field cron (e.g. <span className="mono">*/15 * * * *</span>) or descriptor
              (<span className="mono">@hourly</span>, <span className="mono">@every 5m</span>).
              Runs persistently in the background even when no browser is open.
            </p>
            <div className="field">
              <label htmlFor="sched-title">Title (optional)</label>
              <input
                id="sched-title"
                className="input"
                value={schedTitle}
                onChange={(e) => setSchedTitle(e.target.value)}
                placeholder="e.g. Hourly workspace health check"
              />
            </div>
            <div className="row">
              <div className="field" style={{ flex: 1, minWidth: '180px' }}>
                <label htmlFor="sched-cron">Cron Expression</label>
                <input
                  id="sched-cron"
                  className="input mono"
                  value={schedCron}
                  onChange={(e) => setSchedCron(e.target.value)}
                  placeholder="*/15 * * * *"
                  required
                />
              </div>
              <div className="field" style={{ minWidth: '170px' }}>
                <label htmlFor="sched-policy">Catchup Policy</label>
                <select
                  id="sched-policy"
                  className="input"
                  value={schedPolicy}
                  onChange={(e) => setSchedPolicy(e.target.value as CatchupPolicy)}
                >
                  <option value="skip">skip (jump to next slot)</option>
                  <option value="run_once">run_once (trigger once after downtime)</option>
                </select>
              </div>
            </div>
            <div className="field">
              <label htmlFor="sched-goal">Goal</label>
              <textarea
                id="sched-goal"
                className="textarea"
                value={schedGoal}
                onChange={(e) => setSchedGoal(e.target.value)}
                placeholder="Describe the goal to execute when this schedule triggers..."
                required
              />
            </div>
            <div className="field">
              <label htmlFor="sched-acceptance">Acceptance Criteria (optional)</label>
              <input
                id="sched-acceptance"
                className="input"
                value={schedAcceptance}
                onChange={(e) => setSchedAcceptance(e.target.value)}
                placeholder="e.g. status.md verified"
              />
            </div>
            <div className="row">
              <button type="submit" className="btn btn-primary" disabled={schedBusy}>
                {schedBusy ? 'Saving...' : 'Create Schedule'}
              </button>
            </div>
          </form>

          <section className="card">
            <h2>Configured Schedules ({schedules.length})</h2>
            {schedules.length === 0 ? (
              <p className="muted">No schedules configured yet.</p>
            ) : (
              <div className="task-list">
                {schedules.map((sc) => (
                  <div key={sc.id} className="step-row">
                    <div className="task-head">
                      <strong>{sc.title}</strong>
                      <span className={`badge ${sc.enabled ? 'completed' : 'paused'}`}>
                        {sc.enabled ? 'enabled' : 'disabled'}
                      </span>
                    </div>
                    <div className="muted mono">
                      {sc.cron_expr} · policy={sc.catchup_policy} · {sc.id}
                    </div>
                    <div>{sc.goal}</div>
                    <div className="muted mono">
                      next: {sc.next_run_at ?? '—'} · last: {sc.last_run_at ?? 'never'}
                    </div>
                    <div className="row">
                      <button
                        type="button"
                        className="btn"
                        disabled={schedBusy}
                        onClick={() => void handleToggleSchedule(sc)}
                      >
                        {sc.enabled ? 'Disable' : 'Enable'}
                      </button>
                      {sc.last_task_id && (
                        <button
                          type="button"
                          className="btn"
                          onClick={() => {
                            setSelectedTaskId(sc.last_task_id ?? '');
                            setView('workspace');
                            setMobilePane('inspector');
                          }}
                        >
                          Last Task ({sc.last_task_id})
                        </button>
                      )}
                      <button
                        type="button"
                        className="btn btn-danger"
                        disabled={schedBusy}
                        onClick={() => void handleDeleteSchedule(sc.id)}
                      >
                        Delete
                      </button>
                    </div>
                  </div>
                ))}
              </div>
            )}
          </section>
        </main>
      ) : view === 'settings' ? (
        <main className="settings-wrap" style={{ display: 'flex', flexDirection: 'column', gap: '1rem' }}>
          <form className="card" onSubmit={handleSaveProvider}>
            <h2>Provider Configuration</h2>
            <p className="muted">
              OpenAI-compatible endpoint. API keys are stored server-side and never returned to
              the browser.
            </p>
            <div className="row">
              <span className={`status-pill ${provider.has_key ? 'live' : 'warn'}`}>
                {provider.has_key
                  ? `API key configured (${provider.credential_source ?? 'store'})`
                  : 'No API key for active origin'}
              </span>
              {provider.resolved_protocol && (
                <span className="status-pill">Protocol: {provider.resolved_protocol}</span>
              )}
              {provider.origin && <span className="status-pill mono">{provider.origin}</span>}
            </div>
            {provider.env_key_conflict && (
              <div className="notice-box">
                An environment API key exists for a different origin and was intentionally not
                applied to <span className="mono">{provider.origin}</span> (credential origin
                isolation).
              </div>
            )}
            {(provider.locked_fields?.length ?? 0) > 0 && (
              <div className="notice-box">
                <strong>Environment-locked fields:</strong>{' '}
                <span className="mono">{provider.locked_fields?.join(', ')}</span>. Locked fields
                are controlled by server environment variables and cannot be edited here; unset them
                in <span className="mono">/etc/new-agent/new-agent.env</span> and restart to manage
                them in Web UI.
              </div>
            )}
            <div className="row">
              <div className="field" style={{ flex: 1 }}>
                <label htmlFor="prov-name">
                  Provider Type{' '}
                  {fieldSourceLabel('name') && (
                    <span className="muted mono">({fieldSourceLabel('name')})</span>
                  )}
                </label>
                <select
                  id="prov-name"
                  className="input"
                  value={provName || 'openai-compatible'}
                  onChange={(e) => setProvName(e.target.value)}
                  disabled={isFieldLocked('name')}
                >
                  <option value="openai">openai (OpenAI native defaults)</option>
                  <option value="openai-compatible">openai-compatible (generic proxy/local)</option>
                </select>
              </div>
              <div className="field" style={{ flex: 1 }}>
                <label htmlFor="prov-protocol">
                  Wire Protocol{' '}
                  {fieldSourceLabel('protocol') && (
                    <span className="muted mono">({fieldSourceLabel('protocol')})</span>
                  )}
                </label>
                <select
                  id="prov-protocol"
                  className="input"
                  value={provProtocol}
                  onChange={(e) => setProvProtocol(e.target.value)}
                  disabled={isFieldLocked('protocol')}
                >
                  <option value="auto">auto (Responses for OpenAI GPT-6 Luna)</option>
                  <option value="responses">responses (/v1/responses)</option>
                  <option value="chat_completions">chat_completions (/v1/chat/completions)</option>
                </select>
              </div>
            </div>
            <div className="field">
              <label htmlFor="prov-url">
                Base URL (changing origin never reuses prior origin key){' '}
                {fieldSourceLabel('base_url') && (
                  <span className="muted mono">({fieldSourceLabel('base_url')})</span>
                )}
              </label>
              <input
                id="prov-url"
                className="input mono"
                value={provBaseUrl}
                onChange={(e) => setProvBaseUrl(e.target.value)}
                placeholder="https://api.openai.com/v1"
                disabled={isFieldLocked('base_url')}
                required
              />
            </div>
            <div className="row">
              <div className="field" style={{ flex: 1 }}>
                <label htmlFor="prov-model">
                  Model{' '}
                  {fieldSourceLabel('model') && (
                    <span className="muted mono">({fieldSourceLabel('model')})</span>
                  )}
                </label>
                <input
                  id="prov-model"
                  className="input mono"
                  value={provModel}
                  onChange={(e) => setProvModel(e.target.value)}
                  placeholder="gpt-6-luna"
                  disabled={isFieldLocked('model')}
                  required
                />
              </div>
              <div className="field" style={{ flex: 1 }}>
                <label htmlFor="prov-effort">
                  Reasoning Effort (OpenAI only){' '}
                  {fieldSourceLabel('reasoning_effort') && (
                    <span className="muted mono">({fieldSourceLabel('reasoning_effort')})</span>
                  )}
                </label>
                <select
                  id="prov-effort"
                  className="input"
                  value={provReasoningEffort}
                  onChange={(e) => setProvReasoningEffort(e.target.value)}
                  disabled={isFieldLocked('reasoning_effort')}
                >
                  <option value="">auto (default medium on Responses)</option>
                  <option value="none">none</option>
                  <option value="low">low</option>
                  <option value="medium">medium</option>
                  <option value="high">high</option>
                  <option value="xhigh">xhigh</option>
                  <option value="max">max</option>
                </select>
              </div>
            </div>
            <div className="field">
              <label htmlFor="prov-key">
                API Key for Active Origin{' '}
                {fieldSourceLabel('api_key') && (
                  <span className="muted mono">({fieldSourceLabel('api_key')})</span>
                )}
              </label>
              <input
                id="prov-key"
                className="input mono"
                type="password"
                value={provApiKey}
                onChange={(e) => setProvApiKey(e.target.value)}
                placeholder={
                  isFieldLocked('api_key')
                    ? 'Controlled by NEW_AGENT_API_KEY for this origin'
                    : 'sk-... (leave blank to keep existing for this origin)'
                }
                disabled={isFieldLocked('api_key')}
              />
            </div>
            {provSavedMsg && <div className="muted">{provSavedMsg}</div>}
            <div className="row">
              <button
                type="submit"
                className="btn btn-primary"
                disabled={allProviderFieldsLocked}
              >
                {allProviderFieldsLocked ? 'Locked by Environment' : 'Save Provider'}
              </button>
              <button type="button" className="btn btn-danger" onClick={() => void handleLogout()}>
                Log Out
              </button>
            </div>
          </form>

          <section className="card">
            <h2>Tool Execution Review (exec_cmd &amp; browser_interact)</h2>
            <div className="row">
              <span
                className={`status-pill ${
                  toolReview?.bypass
                    ? 'warn'
                    : toolReview?.configured && !toolReview?.error
                      ? 'live'
                      : 'warn'
                }`}
              >
                Mode: {toolReview?.mode ?? 'review'}
              </span>
              {!toolReview?.bypass && (
                <span className={`status-pill ${toolReview?.configured ? 'live' : 'warn'}`}>
                  {toolReview?.configured
                    ? `Configured (${toolReview.model || 'env model'})`
                    : 'Admin env config required (fail-closed)'}
                </span>
              )}
            </div>
            {toolReview?.error && <div className="error-banner">{toolReview.error}</div>}
            {toolReview?.bypass ? (
              <div className="error-banner">
                <strong>Warning:</strong> Explicit{' '}
                <span className="mono">NEW_AGENT_TOOL_REVIEW_MODE=full_access</span> bypass is
                active. Shell and browser operations skip OpenAI risk review and user approval
                prompts. Existing timeouts, output caps, and browser SSRF checks remain active.
              </div>
            ) : (
              <div className="notice-box">
                Fixed OpenAI Decisions endpoint:{' '}
                <span className="mono">
                  {toolReview?.endpoint ?? 'https://api.openai.com/v1/decisions'}
                </span>{' '}
                (model <span className="mono">{toolReview?.model || 'gpt-6-luna'}</span>).
                Credentials are read strictly from server environment variables (
                <span className="mono">NEW_AGENT_REVIEW_API_KEY</span> /{' '}
                <span className="mono">OPENAI_API_KEY</span>; optional{' '}
                <span className="mono">NEW_AGENT_REVIEW_MODEL=gpt-6-luna</span>) and never exposed
                here.
              </div>
            )}
            <p className="muted">
              Decisions score (6 ordered rubric levels 0–5 mapped as <span className="mono">score * 20</span> to 0–100) is an uncalibrated model estimate, not a calibrated probability, guarantee, or security sandbox. Operations estimated &le; 60 execute automatically; operations &gt; 60 prompt for single-use human approval with a 5-minute default-deny timeout. Any reviewer error fails closed.
            </p>
            <p className="muted">
              <strong>Data disclosure:</strong> In review mode, bounded task title/goal/constraints
              and redacted tool arguments for <span className="mono">exec_cmd</span> and{' '}
              <span className="mono">browser_interact</span> are sent to the OpenAI Decisions API
              for review. Avoid placing secrets in commands or URLs.
            </p>
          </section>
        </main>
      ) : (
        <main className="main-grid">
          <div className="mobile-tabs">
            <button
              type="button"
              className={`btn ${mobilePane === 'chat' ? 'btn-active' : ''}`}
              onClick={() => setMobilePane('chat')}
            >
              Goal & Tasks ({tasks.length})
            </button>
            <button
              type="button"
              className={`btn ${mobilePane === 'inspector' ? 'btn-active' : ''}`}
              onClick={() => setMobilePane('inspector')}
            >
              Inspector
            </button>
          </div>

          <section className={`card ${mobilePane === 'inspector' ? 'hidden-mobile' : ''}`}>
            <h2>
              {taskMode === 'execution' ? 'New Persistent Execution Task' : 'New Conversation'}
            </h2>
            <form onSubmit={handleCreateTask} className="field" style={{ gap: '0.65rem' }}>
              <div className="field">
                <label htmlFor="task-mode-select">Task Mode</label>
                <select
                  id="task-mode-select"
                  className="input"
                  value={taskMode}
                  onChange={(e) => setTaskMode(e.target.value as TaskMode)}
                >
                  <option value="conversation">
                    conversation (default — direct assistant reply with session context)
                  </option>
                  <option value="execution">
                    execution (persistent task — requires verified workspace/artifact evidence)
                  </option>
                </select>
              </div>
              <div className="field">
                <label htmlFor="goal-input">
                  {taskMode === 'execution' ? 'Execution Goal' : 'Message'}
                </label>
                <textarea
                  id="goal-input"
                  className="textarea"
                  value={goal}
                  onChange={(e) => setGoal(e.target.value)}
                  placeholder={
                    taskMode === 'execution'
                      ? 'Describe the persistent objective to execute and verify in the workspace...'
                      : 'Ask a question or continue the conversation...'
                  }
                  required
                />
              </div>
              {taskMode === 'execution' && (
                <>
                  <div className="field">
                    <label htmlFor="acceptance-input">
                      Acceptance Criteria (optional; one per line — derived server-side into
                      immutable rules)
                    </label>
                    <textarea
                      id="acceptance-input"
                      className="textarea"
                      value={acceptance}
                      onChange={(e) => setAcceptance(e.target.value)}
                      placeholder="e.g.&#10;- report.txt contains PASS&#10;- notes/checklist.txt exists"
                    />
                  </div>
                  <div className="field">
                    <label htmlFor="constraints-input">Constraints (optional)</label>
                    <input
                      id="constraints-input"
                      className="input"
                      value={constraints}
                      onChange={(e) => setConstraints(e.target.value)}
                      placeholder="e.g. Write files under notes/ only"
                    />
                  </div>
                </>
              )}
              <div className="row">
                <button type="submit" className="btn btn-primary" disabled={submitting}>
                  {submitting
                    ? 'Submitting...'
                    : taskMode === 'execution'
                      ? 'Start Persistent Execution Task'
                      : 'Send Message'}
                </button>
              </div>
            </form>

            <h3>Tasks ({tasks.length})</h3>
            {tasks.length === 0 ? (
              <p className="muted">No tasks yet. Submit a goal above to begin.</p>
            ) : (
              <div className="task-list">
                {tasks.map((t) => (
                  <button
                    key={t.id}
                    type="button"
                    className={`task-item ${t.id === selectedTaskId ? 'selected' : ''}`}
                    onClick={() => {
                      setSelectedTaskId(t.id);
                      setMobilePane('inspector');
                    }}
                  >
                    <div className="task-head">
                      <strong>{t.title}</strong>
                      <div className="row">
                        <span className="status-pill">{t.mode ?? 'execution'}</span>
                        <span className={`badge ${t.status}`}>{t.status}</span>
                      </div>
                    </div>
                    <div className="muted">
                      {t.parent_task_id ? `subtask of ${t.parent_task_id} · ` : ''}
                      {t.next_step || t.goal} · steps {t.usage.steps}/{t.budget.max_steps}
                    </div>
                  </button>
                ))}
              </div>
            )}

            <h3>Session Feed ({messages.length})</h3>
            <div className="row" style={{ marginBottom: '0.4rem' }}>
              {hasOlderMessages && (
                <button
                  type="button"
                  className="btn"
                  disabled={loadingOlderMessages}
                  onClick={() => void loadOlderMessages()}
                >
                  {loadingOlderMessages ? 'Loading…' : 'Load older messages'}
                </button>
              )}
              {hasNewerMessages && (
                <button
                  type="button"
                  className="btn btn-primary"
                  disabled={loadingOlderMessages}
                  onClick={() => void jumpToLatestMessages()}
                >
                  Jump to latest messages
                </button>
              )}
            </div>
            {messages.length === 0 ? (
              <p className="muted">No messages recorded in this session yet.</p>
            ) : (
              <div className="message-list">
                {messages.map((m) => (
                  <div key={m.id} className={`message-bubble role-${m.role}`}>
                    <div className="muted" style={{ marginBottom: '0.2rem' }}>
                      {m.role}
                      {m.tool_name ? ` (${m.tool_name})` : ''}
                    </div>
                    <div>{m.content || m.tool_calls_json}</div>
                  </div>
                ))}
              </div>
            )}
          </section>

          <aside className={`card ${mobilePane === 'chat' ? 'hidden-mobile' : ''}`}>
            <h2>Task Inspector</h2>
            {!activeTask ? (
              <p className="muted">Select a task to inspect steps, controls, and artifacts.</p>
            ) : (
              <>
                <div className="task-head">
                  <strong>{activeTask.title}</strong>
                  <div className="row">
                    <span className="status-pill">{activeTask.mode ?? 'execution'}</span>
                    <span className={`badge ${activeTask.status}`}>{activeTask.status}</span>
                  </div>
                </div>
                <div className="muted mono">
                  {activeTask.id} · rev {activeTask.revision} · steps {activeTask.usage.steps}/
                  {activeTask.budget.max_steps} · tools {activeTask.usage.tool_calls}/
                  {activeTask.budget.max_tool_calls}
                </div>
                {activeTask.parent_task_id && (
                  <div className="row">
                    <span className="muted">Parent Task:</span>
                    <button
                      type="button"
                      className="btn"
                      onClick={() => setSelectedTaskId(activeTask.parent_task_id ?? '')}
                    >
                      {activeTask.parent_task_id}
                    </button>
                  </div>
                )}
                {activeTask.wakeup && activeTask.wakeup.kind && (
                  <div className="muted mono">
                    waiting on {activeTask.wakeup.kind}
                    {activeTask.wakeup.ref_id ? ` (${activeTask.wakeup.ref_id})` : ''}
                  </div>
                )}
                <div>
                  <div className="muted">Goal</div>
                  <div>{activeTask.goal}</div>
                </div>
                {activeTask.acceptance_criteria && (
                  <div>
                    <div className="muted">Acceptance Criteria</div>
                    <div>{activeTask.acceptance_criteria}</div>
                  </div>
                )}
                {activeTask.next_step && (
                  <div>
                    <div className="muted">Next Step</div>
                    <div>{activeTask.next_step}</div>
                  </div>
                )}
                {activeTask.error_reason && (
                  <div className="error-banner">{activeTask.error_reason}</div>
                )}

                <div className="row">
                  <button
                    type="button"
                    className="btn"
                    disabled={controlBusy}
                    onClick={() => void handleControl('pause')}
                  >
                    Pause
                  </button>
                  <button
                    type="button"
                    className="btn btn-primary"
                    disabled={controlBusy}
                    onClick={() => void handleControl('resume')}
                  >
                    Resume
                  </button>
                  <button
                    type="button"
                    className="btn btn-danger"
                    disabled={controlBusy}
                    onClick={() => void handleControl('cancel')}
                  >
                    Cancel
                  </button>
                </div>

                <form
                  className="row"
                  onSubmit={(e) => {
                    e.preventDefault();
                    if (steerText.trim()) {
                      void handleControl('steer', steerText.trim());
                    }
                  }}
                >
                  <input
                    className="input"
                    style={{ flex: 1, minWidth: '160px' }}
                    value={steerText}
                    onChange={(e) => setSteerText(e.target.value)}
                    placeholder="Add steering instruction or correction..."
                  />
                  <button type="submit" className="btn" disabled={controlBusy || !steerText.trim()}>
                    Steer
                  </button>
                </form>

                {taskDetail && taskDetail.subtasks && taskDetail.subtasks.length > 0 && (
                  <>
                    <h3>Subtasks ({taskDetail.subtasks.length})</h3>
                    <div className="task-list">
                      {taskDetail.subtasks.map((st) => (
                        <button
                          key={st.id}
                          type="button"
                          className="task-item"
                          onClick={() => setSelectedTaskId(st.id)}
                        >
                          <div className="task-head">
                            <strong>{st.title}</strong>
                            <span className={`badge ${st.status}`}>{st.status}</span>
                          </div>
                          <div className="muted mono">
                            {st.id} · {st.next_step || st.goal}
                          </div>
                        </button>
                      ))}
                    </div>
                  </>
                )}

                {taskDetail && taskDetail.approvals && taskDetail.approvals.length > 0 && (
                  <>
                    <h3>Tool Approvals ({taskDetail.approvals.length})</h3>
                    <div className="step-list">
                      {taskDetail.approvals.map((apr) => (
                        <div key={apr.id} className="step-row">
                          <div className="task-head">
                            <span>
                              <strong className="mono">{apr.tool_name}</strong> · risk estimate{' '}
                              {apr.risk_score}/100
                            </span>
                            <span
                              className={`badge ${
                                apr.status === 'consumed' || apr.status === 'approved'
                                  ? 'completed'
                                  : apr.status === 'pending'
                                    ? 'waiting'
                                    : 'failed'
                              }`}
                            >
                              {apr.status}
                            </span>
                          </div>
                          <div className="muted">{apr.review_reason}</div>
                          <pre className="mono approval-args">{apr.args_summary}</pre>
                          {apr.status === 'pending' && (
                            <div className="row">
                              <button
                                type="button"
                                className="btn btn-primary"
                                disabled={approvalBusyId === apr.id}
                                onClick={() => void handleApprovalDecision(apr.id, true)}
                              >
                                Approve Once
                              </button>
                              <button
                                type="button"
                                className="btn btn-danger"
                                disabled={approvalBusyId === apr.id}
                                onClick={() => void handleApprovalDecision(apr.id, false)}
                              >
                                Reject
                              </button>
                            </div>
                          )}
                        </div>
                      ))}
                    </div>
                  </>
                )}

                {taskDetail && taskDetail.evidence && taskDetail.evidence.length > 0 && (
                  <>
                    <h3>Completion Evidence ({taskDetail.evidence.length})</h3>
                    <div className="artifact-list">
                      {taskDetail.evidence.map((ev) => (
                        <div key={ev.id} className="artifact-row">
                          <div className="task-head">
                            <strong>{ev.criterion_text}</strong>
                            <span className="badge completed">{ev.evidence_kind}</span>
                          </div>
                          <div className="muted mono">
                            artifact={ev.artifact_id} · sha256:{ev.artifact_sha256.slice(0, 12)}
                          </div>
                        </div>
                      ))}
                    </div>
                  </>
                )}

                <h3>Artifacts ({taskDetail?.artifacts.length ?? 0})</h3>
                {!taskDetail || taskDetail.artifacts.length === 0 ? (
                  <p className="muted">No artifacts recorded yet.</p>
                ) : (
                  <div className="artifact-list">
                    {taskDetail.artifacts.map((a) => (
                      <div key={a.id} className="artifact-row">
                        <div className="task-head">
                          <a
                            className="artifact-link"
                            href={artifactContentUrl(a.id)}
                            target="_blank"
                            rel="noreferrer"
                          >
                            {a.name}
                          </a>
                          <span className={`badge ${a.verified ? 'completed' : 'waiting'}`}>
                            {a.verified ? 'verified' : a.kind}
                          </span>
                        </div>
                        <div className="muted mono">
                          {a.size_bytes} B · sha256:{a.sha256.slice(0, 12)}
                        </div>
                        {a.mime_type.startsWith('image/') && (
                          <img
                            className="artifact-preview"
                            src={artifactContentUrl(a.id)}
                            alt={a.name}
                            loading="lazy"
                          />
                        )}
                      </div>
                    ))}
                  </div>
                )}

                <h3>Steps ({taskDetail?.steps.length ?? 0})</h3>
                {!taskDetail || taskDetail.steps.length === 0 ? (
                  <p className="muted">No execution steps recorded yet.</p>
                ) : (
                  <div className="step-list">
                    {taskDetail.steps.map((s) => (
                      <div key={s.id} className="step-row">
                        <div className="task-head">
                          <span>
                            #{s.seq} · <strong>{s.title}</strong>
                          </span>
                          <span className={`badge ${s.status === 'failed' ? 'failed' : 'completed'}`}>
                            {s.kind}/{s.status}
                          </span>
                        </div>
                        {s.summary && <div className="muted mono">{s.summary}</div>}
                      </div>
                    ))}
                  </div>
                )}
              </>
            )}
          </aside>
        </main>
      )}
    </div>
  );
}
