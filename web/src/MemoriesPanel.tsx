import { useCallback, useEffect, useMemo, useState } from 'react';
import type { FormEvent } from 'react';
import {
  correctMemory,
  correctMemoryMigration,
  createMemory,
  deleteMemory,
  listMemoryMigrations,
  listOrSearchMemories,
  migrateQuarantinedMemory,
  previewQuarantinedMemoryMigration,
} from './api';
import {
  applyConflictPreview,
  canSubmitMigration,
  emptyMigrationDraft,
  updateMigrationTarget,
} from './memoryMigration';
import type { ConflictResolutionChoice, MigrationDraft } from './memoryMigration';
import type { Memory, MemoryMigrationRecord, Session } from './types';

interface MemoriesPanelProps {
  sessionId: string;
  sessions: Session[];
  initialMemories: Memory[];
  onChanged: () => Promise<void>;
  onError: (msg: string) => void;
}

const QUARANTINE_PAGE_SIZE = 10;

export function MemoriesPanel({
  sessionId,
  sessions,
  initialMemories,
  onChanged,
  onError,
}: MemoriesPanelProps) {
  const [memories, setMemories] = useState<Memory[]>(initialMemories);
  const [query, setQuery] = useState('');
  const [scopeFilter, setScopeFilter] = useState('');
  const [catFilter, setCatFilter] = useState('');
  const [busy, setBusy] = useState(false);

  // Quarantine review + pagination + migration drafts
  const [showQuarantined, setShowQuarantined] = useState(false);
  const [quarantineOffset, setQuarantineOffset] = useState(0);
  const [quarantineTotal, setQuarantineTotal] = useState(0);
  const [quarantineHasMore, setQuarantineHasMore] = useState(false);
  const [migrationDrafts, setMigrationDrafts] = useState<Record<string, MigrationDraft>>({});
  const [previewLoading, setPreviewLoading] = useState<Record<string, boolean>>({});

  // Migration history + undo/reassign
  const [migrations, setMigrations] = useState<MemoryMigrationRecord[]>([]);
  const [migrationsTotal, setMigrationsTotal] = useState(0);
  const [reassignTargets, setReassignTargets] = useState<Record<string, string>>({});

  // Create form
  const [category, setCategory] = useState('fact');
  const [keyName, setKeyName] = useState('');
  const [source, setSource] = useState('user');
  const [content, setContent] = useState('');

  // Inline correction state
  const [correctingId, setCorrectingId] = useState('');
  const [correctContent, setCorrectContent] = useState('');

  const validSessionIds = useMemo(() => {
    const ids = sessions.map((s) => s.id).filter(Boolean);
    if (sessionId && !ids.includes(sessionId)) {
      ids.unshift(sessionId);
    }
    return ids;
  }, [sessions, sessionId]);

  useEffect(() => {
    if (!showQuarantined && !query && !scopeFilter && !catFilter) {
      setMemories(initialMemories);
    }
  }, [initialMemories, query, scopeFilter, catFilter, showQuarantined]);

  const loadQuarantinePage = useCallback(
    async (offset: number) => {
      setBusy(true);
      onError('');
      try {
        const [qRes, histRes] = await Promise.all([
          listOrSearchMemories({
            include_quarantined: true,
            limit: QUARANTINE_PAGE_SIZE,
            offset,
          }),
          listMemoryMigrations(20, 0),
        ]);
        setMemories(qRes.memories);
        setQuarantineOffset(offset);
        setQuarantineTotal(qRes.total ?? qRes.memories.length);
        setQuarantineHasMore(Boolean(qRes.has_more));
        setMigrations(histRes.migrations ?? []);
        setMigrationsTotal(histRes.total ?? 0);
      } catch (err) {
        onError(err instanceof Error ? err.message : 'Failed to load quarantined legacy memories');
      } finally {
        setBusy(false);
      }
    },
    [onError],
  );

  const runSearch = useCallback(async () => {
    if (showQuarantined) {
      await loadQuarantinePage(quarantineOffset);
      return;
    }
    setBusy(true);
    onError('');
    try {
      const res = await listOrSearchMemories({
        session_id: sessionId,
        q: query.trim() || undefined,
        scope: scopeFilter.trim() || undefined,
        category: catFilter.trim() || undefined,
        limit: 25,
      });
      setMemories(res.memories);
    } catch (err) {
      onError(err instanceof Error ? err.message : 'Failed to query memories');
    } finally {
      setBusy(false);
    }
  }, [sessionId, query, scopeFilter, catFilter, showQuarantined, quarantineOffset, loadQuarantinePage, onError]);

  const handleCreate = async (e: FormEvent) => {
    e.preventDefault();
    if (!content.trim() || busy) return;
    setBusy(true);
    onError('');
    try {
      await createMemory({
        category: category.trim() || 'fact',
        session_id: sessionId,
        key: keyName.trim() || undefined,
        source: source.trim() || 'user',
        content: content.trim(),
        replace_existing_key: Boolean(keyName.trim()),
      });
      setKeyName('');
      setContent('');
      await onChanged();
      await runSearch();
    } catch (err) {
      onError(err instanceof Error ? err.message : 'Failed to save memory');
    } finally {
      setBusy(false);
    }
  };

  const handleCorrectSubmit = async (id: string) => {
    if (!correctContent.trim() || busy) return;
    setBusy(true);
    onError('');
    try {
      await correctMemory(id, correctContent.trim(), 'user_correction');
      setCorrectingId('');
      setCorrectContent('');
      await onChanged();
      await runSearch();
    } catch (err) {
      onError(err instanceof Error ? err.message : 'Failed to correct memory');
    } finally {
      setBusy(false);
    }
  };

  const handleDelete = async (id: string) => {
    if (busy) return;
    setBusy(true);
    onError('');
    try {
      await deleteMemory(id);
      await onChanged();
      await runSearch();
    } catch (err) {
      onError(err instanceof Error ? err.message : 'Failed to delete memory');
    } finally {
      setBusy(false);
    }
  };

  const handleTargetChange = async (mem: Memory, nextTarget: string) => {
    // Changing target session immediately clears prior confirmation and stale conflicts.
    setMigrationDrafts((prev) => ({
      ...prev,
      [mem.id]: updateMigrationTarget(prev[mem.id], nextTarget),
    }));
    const trimmed = nextTarget.trim();
    if (!trimmed) {
      return;
    }
    setPreviewLoading((prev) => ({ ...prev, [mem.id]: true }));
    onError('');
    try {
      const preview = await previewQuarantinedMemoryMigration(mem.id, trimmed);
      setMigrationDrafts((prev) => ({
        ...prev,
        [mem.id]: applyConflictPreview(prev[mem.id], trimmed, preview.conflicts ?? [], mem.content),
      }));
    } catch (err) {
      onError(err instanceof Error ? err.message : 'Failed to check target session conflicts');
    } finally {
      setPreviewLoading((prev) => ({ ...prev, [mem.id]: false }));
    }
  };

  const handleCancelMigration = (memoryId: string) => {
    setMigrationDrafts((prev) => ({
      ...prev,
      [memoryId]: emptyMigrationDraft(),
    }));
  };

  const handleMigrate = async (mem: Memory) => {
    const draft = migrationDrafts[mem.id];
    if (!canSubmitMigration(draft, validSessionIds) || busy) return;
    setBusy(true);
    onError('');
    try {
      const resolution =
        draft.conflicts.length > 0 && draft.conflictResolution
          ? (draft.conflictResolution as 'keep' | 'replace' | 'merge')
          : undefined;
      await migrateQuarantinedMemory(
        mem.id,
        draft.targetSessionId,
        true,
        resolution,
        resolution === 'merge' ? draft.mergedContent.trim() : undefined,
      );
      setMigrationDrafts((prev) => ({ ...prev, [mem.id]: emptyMigrationDraft() }));
      await onChanged();
      const nextOffset =
        memories.length === 1 && quarantineOffset >= QUARANTINE_PAGE_SIZE
          ? quarantineOffset - QUARANTINE_PAGE_SIZE
          : quarantineOffset;
      await loadQuarantinePage(nextOffset);
    } catch (err) {
      onError(err instanceof Error ? err.message : 'Failed to migrate legacy memory');
    } finally {
      setBusy(false);
    }
  };

  const handleUndoMigration = async (mig: MemoryMigrationRecord) => {
    if (busy) return;
    setBusy(true);
    onError('');
    try {
      await correctMemoryMigration(mig.id, { action: 'undo', confirm: true });
      await onChanged();
      await loadQuarantinePage(0);
    } catch (err) {
      onError(err instanceof Error ? err.message : 'Failed to undo memory migration');
    } finally {
      setBusy(false);
    }
  };

  const handleReassignMigration = async (mig: MemoryMigrationRecord) => {
    const target = (reassignTargets[mig.id] || '').trim();
    if (!target || busy) return;
    setBusy(true);
    onError('');
    try {
      await correctMemoryMigration(mig.id, {
        action: 'reassign',
        target_session_id: target,
        confirm: true,
      });
      setReassignTargets((prev) => ({ ...prev, [mig.id]: '' }));
      await onChanged();
      await loadQuarantinePage(quarantineOffset);
    } catch (err) {
      onError(err instanceof Error ? err.message : 'Failed to reassign memory migration');
    } finally {
      setBusy(false);
    }
  };

  const handleToggleQuarantineReview = async () => {
    const next = !showQuarantined;
    setShowQuarantined(next);
    setQuery('');
    setScopeFilter('');
    setCatFilter('');
    if (!next) {
      setMemories(initialMemories);
      await onChanged();
      return;
    }
    await loadQuarantinePage(0);
  };

  const currentPage = Math.floor(quarantineOffset / QUARANTINE_PAGE_SIZE) + 1;

  return (
    <main className="panel-grid">
      <section className="card">
        <h2>Add Memory</h2>
        <div className="notice-box">
          Memories are versioned in SQLite. ContextBuilder injects only a small relevant subset per
          task and deduplicates same-key entries rather than dumping the entire database.
        </div>
        <form className="field" style={{ gap: '0.65rem' }} onSubmit={handleCreate}>
          <div className="row">
            <div className="field" style={{ flex: 1, minWidth: '120px' }}>
              <label htmlFor="mem-cat">Category</label>
              <select
                id="mem-cat"
                className="input"
                value={category}
                onChange={(e) => setCategory(e.target.value)}
              >
                <option value="fact">fact</option>
                <option value="preference">preference</option>
                <option value="rule">rule</option>
                <option value="episode">episode</option>
              </select>
            </div>
            <div className="field" style={{ flex: 1, minWidth: '120px' }}>
              <span className="muted">
                Session-only memory: {sessionId} (the server creates its canonical isolated scope)
              </span>
            </div>
          </div>
          <div className="row">
            <div className="field" style={{ flex: 1, minWidth: '120px' }}>
              <label htmlFor="mem-key">Key (optional)</label>
              <input
                id="mem-key"
                className="input mono"
                value={keyName}
                onChange={(e) => setKeyName(e.target.value)}
                placeholder="e.g. deploy_target"
              />
            </div>
            <div className="field" style={{ flex: 1, minWidth: '120px' }}>
              <label htmlFor="mem-src">Source</label>
              <input
                id="mem-src"
                className="input"
                value={source}
                onChange={(e) => setSource(e.target.value)}
                placeholder="user"
              />
            </div>
          </div>
          <div className="field">
            <label htmlFor="mem-content">Content</label>
            <textarea
              id="mem-content"
              className="textarea"
              value={content}
              onChange={(e) => setContent(e.target.value)}
              placeholder="e.g. 树莓派生产环境部署使用 Alpine Linux 与 OpenRC"
              required
            />
          </div>
          <button type="submit" className="btn btn-primary" disabled={busy}>
            {busy ? 'Saving...' : 'Save Memory'}
          </button>
        </form>
      </section>

      <section className="card">
        <h2>
          {showQuarantined
            ? `Isolated Legacy Memories (${quarantineTotal} total, page ${currentPage})`
            : `Bounded Memory Search (${memories.length})`}
        </h2>
        <button
          type="button"
          className="btn"
          disabled={busy}
          onClick={() => void handleToggleQuarantineReview()}
        >
          {showQuarantined ? 'Return to current-session memories' : 'Review isolated legacy memories'}
        </button>
        {showQuarantined ? (
          <div className="field" style={{ gap: '0.5rem', marginTop: '0.5rem' }}>
            <div className="notice-box">
              Legacy ownership is unknown. Nothing is assigned automatically. Choose an existing
              target session, resolve any active same-key conflict (keep / replace / merge), and
              explicitly confirm. Changing the target session clears prior confirmation.
            </div>
            <div className="row">
              <button
                type="button"
                className="btn"
                disabled={busy}
                onClick={() => void loadQuarantinePage(quarantineOffset)}
              >
                Refresh
              </button>
              <button
                type="button"
                className="btn"
                disabled={busy || quarantineOffset === 0}
                onClick={() =>
                  void loadQuarantinePage(Math.max(0, quarantineOffset - QUARANTINE_PAGE_SIZE))
                }
              >
                Previous Page
              </button>
              <button
                type="button"
                className="btn"
                disabled={busy || !quarantineHasMore}
                onClick={() => void loadQuarantinePage(quarantineOffset + QUARANTINE_PAGE_SIZE)}
              >
                Next Page
              </button>
            </div>
          </div>
        ) : (
          <form
            className="row"
            style={{ marginTop: '0.5rem' }}
            onSubmit={(e) => {
              e.preventDefault();
              void runSearch();
            }}
          >
            <input
              className="input"
              style={{ flex: 2, minWidth: '160px' }}
              value={query}
              onChange={(e) => setQuery(e.target.value)}
              placeholder="Search Chinese or English substrings..."
            />
            <input
              className="input mono"
              style={{ flex: 1, minWidth: '100px' }}
              value={scopeFilter}
              onChange={(e) => setScopeFilter(e.target.value)}
              placeholder="scope"
            />
            <input
              className="input mono"
              style={{ flex: 1, minWidth: '100px' }}
              value={catFilter}
              onChange={(e) => setCatFilter(e.target.value)}
              placeholder="category"
            />
            <button type="submit" className="btn btn-primary" disabled={busy}>
              Search
            </button>
          </form>
        )}

        {memories.length === 0 ? (
          <p className="muted">
            {showQuarantined ? 'No isolated legacy memories remain.' : 'No active memories matched.'}
          </p>
        ) : (
          <div className="task-list">
            {memories.map((m) => {
              const draft = migrationDrafts[m.id] ?? emptyMigrationDraft();
              const checkingConflicts = Boolean(previewLoading[m.id]);
              return (
                <div key={m.id} className="step-row">
                  <div className="task-head">
                    <strong>
                      {m.category}
                      {m.key ? ` · ${m.key}` : ''}
                    </strong>
                    <span className="badge completed">v{m.version}</span>
                  </div>
                  <div>{m.content}</div>
                  <div className="muted mono">
                    scope={m.scope} · source={m.source || '—'} · {m.id}
                  </div>
                  {m.scope.startsWith('quarantine:legacy:') ? (
                    <div className="field" style={{ marginTop: '0.35rem', gap: '0.45rem' }}>
                      <p className="muted">
                        This legacy row is isolated because its session cannot be inferred. Select an
                        existing target session to preview conflicts before confirming.
                      </p>
                      <select
                        className="input mono"
                        aria-label={`Target session for ${m.id}`}
                        value={draft.targetSessionId}
                        onChange={(e) => void handleTargetChange(m, e.target.value)}
                      >
                        <option value="">-- Select existing target session --</option>
                        {validSessionIds.map((sid) => (
                          <option key={sid} value={sid}>
                            {sid}
                          </option>
                        ))}
                      </select>

                      {checkingConflicts && (
                        <p className="muted">Checking target session for active same-key conflicts...</p>
                      )}

                      {draft.conflicts.length > 0 && (
                        <div className="notice-box" style={{ borderColor: '#d97706' }}>
                          <strong>
                            Active conflict in session &ldquo;{draft.targetSessionId}&rdquo; (
                            {m.category} · {m.key}):
                          </strong>
                          {draft.conflicts.map((c) => (
                            <div key={c.id} className="mono" style={{ marginTop: '0.25rem' }}>
                              Existing v{c.version}: {c.content}
                            </div>
                          ))}
                          <div className="row" style={{ marginTop: '0.45rem', flexWrap: 'wrap' }}>
                            {(['keep', 'replace', 'merge'] as ConflictResolutionChoice[]).map((choice) => (
                              <label key={choice} className="row">
                                <input
                                  type="radio"
                                  name={`conflict-${m.id}`}
                                  checked={draft.conflictResolution === choice}
                                  onChange={() =>
                                    setMigrationDrafts((prev) => ({
                                      ...prev,
                                      [m.id]: {
                                        ...(prev[m.id] ?? emptyMigrationDraft()),
                                        conflictResolution: choice,
                                      },
                                    }))
                                  }
                                />
                                {choice === 'keep'
                                  ? 'Keep existing'
                                  : choice === 'replace'
                                    ? 'Replace with legacy'
                                    : 'Merge'}
                              </label>
                            ))}
                          </div>
                          {draft.conflictResolution === 'merge' && (
                            <textarea
                              className="textarea"
                              style={{ marginTop: '0.35rem' }}
                              value={draft.mergedContent}
                              onChange={(e) =>
                                setMigrationDrafts((prev) => ({
                                  ...prev,
                                  [m.id]: {
                                    ...(prev[m.id] ?? emptyMigrationDraft()),
                                    mergedContent: e.target.value,
                                  },
                                }))
                              }
                              placeholder="Enter merged memory content..."
                            />
                          )}
                        </div>
                      )}

                      <label className="row">
                        <input
                          type="checkbox"
                          checked={draft.confirmed}
                          disabled={!draft.targetSessionId || checkingConflicts}
                          onChange={(e) =>
                            setMigrationDrafts((prev) => ({
                              ...prev,
                              [m.id]: {
                                ...(prev[m.id] ?? emptyMigrationDraft()),
                                confirmed: e.target.checked,
                              },
                            }))
                          }
                        />
                        I reviewed this memory and explicitly chose session &ldquo;
                        {draft.targetSessionId || '—'}&rdquo;.
                      </label>

                      <div className="row">
                        <button
                          type="button"
                          className="btn btn-primary"
                          disabled={busy || checkingConflicts || !canSubmitMigration(draft, validSessionIds)}
                          onClick={() => void handleMigrate(m)}
                        >
                          Migrate into selected session
                        </button>
                        <button
                          type="button"
                          className="btn"
                          disabled={busy}
                          onClick={() => handleCancelMigration(m.id)}
                        >
                          Cancel
                        </button>
                        <button
                          type="button"
                          className="btn btn-danger"
                          disabled={busy}
                          onClick={() => void handleDelete(m.id)}
                        >
                          Delete isolated memory
                        </button>
                      </div>
                    </div>
                  ) : correctingId === m.id ? (
                    <div className="field" style={{ marginTop: '0.35rem' }}>
                      <textarea
                        className="textarea"
                        value={correctContent}
                        onChange={(e) => setCorrectContent(e.target.value)}
                        placeholder="Enter corrected fact (creates new version and supersedes old)..."
                      />
                      <div className="row">
                        <button
                          type="button"
                          className="btn btn-primary"
                          disabled={busy}
                          onClick={() => void handleCorrectSubmit(m.id)}
                        >
                          Save v{m.version + 1}
                        </button>
                        <button
                          type="button"
                          className="btn"
                          onClick={() => {
                            setCorrectingId('');
                            setCorrectContent('');
                          }}
                        >
                          Cancel
                        </button>
                      </div>
                    </div>
                  ) : (
                    <div className="row">
                      <button
                        type="button"
                        className="btn"
                        disabled={busy}
                        onClick={() => {
                          setCorrectingId(m.id);
                          setCorrectContent(m.content);
                        }}
                      >
                        Correct
                      </button>
                      <button
                        type="button"
                        className="btn btn-danger"
                        disabled={busy}
                        onClick={() => void handleDelete(m.id)}
                      >
                        Delete
                      </button>
                    </div>
                  )}
                </div>
              );
            })}
          </div>
        )}

        {showQuarantined && (
          <div style={{ marginTop: '1.25rem' }}>
            <h3>Legacy Migration History ({migrationsTotal})</h3>
            {migrations.length === 0 ? (
              <p className="muted">No legacy migrations recorded yet.</p>
            ) : (
              <div className="task-list">
                {migrations.map((mig) => (
                  <div key={mig.id} className="step-row">
                    <div className="task-head">
                      <strong>
                        {mig.source_category}
                        {mig.source_key ? ` · ${mig.source_key}` : ''} → {mig.target_session_id}
                      </strong>
                      <span className="badge">
                        {mig.reverted_by_migration_id ? 'corrected' : mig.conflict_resolution}
                      </span>
                    </div>
                    <div>{mig.source_content}</div>
                    <div className="muted mono">
                      original_source={mig.original_source || '—'} · from={mig.source_scope} ·
                      target_mem={mig.target_memory_id}
                    </div>
                    {!mig.reverted_by_migration_id && (
                      <div className="row" style={{ marginTop: '0.35rem', flexWrap: 'wrap' }}>
                        <button
                          type="button"
                          className="btn"
                          disabled={busy}
                          onClick={() => void handleUndoMigration(mig)}
                        >
                          Undo to Quarantine
                        </button>
                        <select
                          className="input mono"
                          style={{ maxWidth: '200px' }}
                          value={reassignTargets[mig.id] || ''}
                          onChange={(e) =>
                            setReassignTargets((prev) => ({ ...prev, [mig.id]: e.target.value }))
                          }
                        >
                          <option value="">Reassign to session...</option>
                          {validSessionIds
                            .filter((sid) => sid !== mig.target_session_id)
                            .map((sid) => (
                              <option key={sid} value={sid}>
                                {sid}
                              </option>
                            ))}
                        </select>
                        <button
                          type="button"
                          className="btn btn-primary"
                          disabled={busy || !(reassignTargets[mig.id] || '').trim()}
                          onClick={() => void handleReassignMigration(mig)}
                        >
                          Reassign
                        </button>
                      </div>
                    )}
                  </div>
                ))}
              </div>
            )}
          </div>
        )}
      </section>
    </main>
  );
}
