import { useCallback, useEffect, useRef, useState } from 'react';
import type { FormEvent } from 'react';
import {
  artifactContentUrl,
  controlTask,
  createTask,
  getAuthStatus,
  getSnapshot,
  getTaskDetail,
  logout,
  makeIdempotencyKey,
  pairDevice,
  updateProvider,
} from './api';
import type {
  Message,
  ProviderConfig,
  ServerEvent,
  Task,
  TaskDetailResponse,
} from './types';

type TopView = 'workspace' | 'settings';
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

  const [tasks, setTasks] = useState<Task[]>([]);
  const [messages, setMessages] = useState<Message[]>([]);
  const [selectedTaskId, setSelectedTaskId] = useState<string>('');
  const selectedTaskIdRef = useRef<string>('');
  const [taskDetail, setTaskDetail] = useState<TaskDetailResponse | null>(null);
  const [bannerError, setBannerError] = useState('');

  // New goal form state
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
    base_url: 'https://api.openai.com/v1',
    model: 'gpt-4o-mini',
    has_key: false,
  });
  const [provBaseUrl, setProvBaseUrl] = useState('');
  const [provModel, setProvModel] = useState('');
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
      const snap = await getSnapshot('default');
      setAppName(snap.app_name || 'new-agent');
      setLatestSeq(snap.latest_seq);
      latestSeqRef.current = snap.latest_seq;
      setTasks(snap.tasks);
      setMessages(snap.messages);
      setProvider(snap.provider);
      setProvBaseUrl((prev) => (prev === '' ? snap.provider.base_url : prev));
      setProvModel((prev) => (prev === '' ? snap.provider.model : prev));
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

      es.onopen = () => {
        setSseState('live');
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
        'run.started',
        'step.recorded',
        'artifact.created',
        'message.appended',
      ];
      for (const et of eventTypes) {
        es.addEventListener(et, handleEvent);
      }

      es.onerror = () => {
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
      const res = await createTask({
        session_id: 'default',
        goal: goal.trim(),
        acceptance_criteria: acceptance.trim() || undefined,
        constraints: constraints.trim() || undefined,
        idempotency_key: pendingIdemKeyRef.current,
      });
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

  const handleSaveProvider = async (e: FormEvent) => {
    e.preventDefault();
    setProvSavedMsg('');
    setBannerError('');
    try {
      const res = await updateProvider({
        base_url: provBaseUrl.trim(),
        model: provModel.trim(),
        api_key: provApiKey.trim() || undefined,
      });
      setProvider(res.provider);
      setProvBaseUrl(res.provider.base_url);
      setProvModel(res.provider.model);
      setProvApiKey('');
      setProvSavedMsg('Provider configuration saved.');
    } catch (err) {
      setBannerError(err instanceof Error ? err.message : 'Failed to save provider config');
    }
  };

  const handleLogout = async () => {
    await logout();
    setAuthenticated(false);
    setTasks([]);
    setMessages([]);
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
            Enter the pairing code printed in the server log or configured via{' '}
            <span className="mono">NEW_AGENT_PAIRING_CODE</span>.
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

      {view === 'settings' ? (
        <main className="settings-wrap">
          <form className="card" onSubmit={handleSaveProvider}>
            <h2>Provider Configuration</h2>
            <p className="muted">
              OpenAI-compatible endpoint. API keys are stored server-side and never returned to
              the browser.
            </p>
            <div className="row">
              <span className={`status-pill ${provider.has_key ? 'live' : 'warn'}`}>
                {provider.has_key ? 'API key configured' : 'No API key saved'}
              </span>
            </div>
            <div className="field">
              <label htmlFor="prov-url">Base URL</label>
              <input
                id="prov-url"
                className="input mono"
                value={provBaseUrl}
                onChange={(e) => setProvBaseUrl(e.target.value)}
                placeholder="https://api.openai.com/v1"
                required
              />
            </div>
            <div className="field">
              <label htmlFor="prov-model">Model</label>
              <input
                id="prov-model"
                className="input mono"
                value={provModel}
                onChange={(e) => setProvModel(e.target.value)}
                placeholder="gpt-4o-mini"
                required
              />
            </div>
            <div className="field">
              <label htmlFor="prov-key">API Key (leave blank to keep existing)</label>
              <input
                id="prov-key"
                className="input mono"
                type="password"
                value={provApiKey}
                onChange={(e) => setProvApiKey(e.target.value)}
                placeholder="sk-..."
              />
            </div>
            {provSavedMsg && <div className="muted">{provSavedMsg}</div>}
            <div className="row">
              <button type="submit" className="btn btn-primary">
                Save Provider
              </button>
              <button type="button" className="btn btn-danger" onClick={() => void handleLogout()}>
                Log Out
              </button>
            </div>
          </form>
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
            <h2>New Persistent Goal</h2>
            <form onSubmit={handleCreateTask} className="field" style={{ gap: '0.65rem' }}>
              <div className="field">
                <label htmlFor="goal-input">Goal</label>
                <textarea
                  id="goal-input"
                  className="textarea"
                  value={goal}
                  onChange={(e) => setGoal(e.target.value)}
                  placeholder="Describe the objective to execute and verify in the workspace..."
                  required
                />
              </div>
              <div className="field">
                <label htmlFor="acceptance-input">
                  Acceptance Criteria (optional; requires verified artifact when set)
                </label>
                <input
                  id="acceptance-input"
                  className="input"
                  value={acceptance}
                  onChange={(e) => setAcceptance(e.target.value)}
                  placeholder="e.g. report.md exists and contains summary"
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
              <div className="row">
                <button type="submit" className="btn btn-primary" disabled={submitting}>
                  {submitting ? 'Submitting...' : 'Start Persistent Task'}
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
                      <span className={`badge ${t.status}`}>{t.status}</span>
                    </div>
                    <div className="muted">
                      {t.next_step || t.goal} · steps {t.usage.steps}/{t.budget.max_steps}
                    </div>
                  </button>
                ))}
              </div>
            )}

            <h3>Session Feed ({messages.length})</h3>
            {messages.length === 0 ? (
              <p className="muted">No messages recorded in this session yet.</p>
            ) : (
              <div className="message-list">
                {messages.slice(-20).map((m) => (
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
                  <span className={`badge ${activeTask.status}`}>{activeTask.status}</span>
                </div>
                <div className="muted mono">
                  {activeTask.id} · rev {activeTask.revision} · steps {activeTask.usage.steps}/
                  {activeTask.budget.max_steps} · tools {activeTask.usage.tool_calls}/
                  {activeTask.budget.max_tool_calls}
                </div>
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
