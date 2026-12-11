import { useCallback, useEffect, useState } from 'react';
import type { FormEvent } from 'react';
import { correctMemory, createMemory, deleteMemory, listOrSearchMemories, migrateQuarantinedMemory } from './api';
import type { Memory } from './types';

interface MemoriesPanelProps {
  sessionId: string;
  initialMemories: Memory[];
  onChanged: () => Promise<void>;
  onError: (msg: string) => void;
}

export function MemoriesPanel({ sessionId, initialMemories, onChanged, onError }: MemoriesPanelProps) {
  const [memories, setMemories] = useState<Memory[]>(initialMemories);
  const [query, setQuery] = useState('');
  const [scopeFilter, setScopeFilter] = useState('');
  const [catFilter, setCatFilter] = useState('');
  const [busy, setBusy] = useState(false);
  const [showQuarantined, setShowQuarantined] = useState(false);
  const [migrationTargets, setMigrationTargets] = useState<Record<string, string>>({});
  const [migrationConfirmed, setMigrationConfirmed] = useState<Record<string, boolean>>({});

  // Create form
  const [category, setCategory] = useState('fact');
  const [keyName, setKeyName] = useState('');
  const [source, setSource] = useState('user');
  const [content, setContent] = useState('');

  // Inline correction state
  const [correctingId, setCorrectingId] = useState('');
  const [correctContent, setCorrectContent] = useState('');

  useEffect(() => {
    if (!showQuarantined && !query && !scopeFilter && !catFilter) {
      setMemories(initialMemories);
    }
  }, [initialMemories, query, scopeFilter, catFilter, showQuarantined]);

  const runSearch = useCallback(async () => {
    setBusy(true);
    onError('');
    try {
      const res = showQuarantined
        ? await listOrSearchMemories({
            include_quarantined: true,
            limit: 100,
          })
        : await listOrSearchMemories({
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
  }, [sessionId, query, scopeFilter, catFilter, showQuarantined, onError]);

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

  const handleMigrate = async (id: string) => {
    const targetSessionID = migrationTargets[id]?.trim() || '';
    if (!targetSessionID || !migrationConfirmed[id] || busy) return;
    setBusy(true);
    onError('');
    try {
      await migrateQuarantinedMemory(id, targetSessionID, true);
      setMigrationTargets((prev) => ({ ...prev, [id]: '' }));
      setMigrationConfirmed((prev) => ({ ...prev, [id]: false }));
      await onChanged();
      await runSearch();
    } catch (err) {
      onError(err instanceof Error ? err.message : 'Failed to migrate legacy memory');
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
    setBusy(true);
    onError('');
    try {
      const result = await listOrSearchMemories({ include_quarantined: true, limit: 100 });
      setMemories(result.memories);
    } catch (err) {
      onError(err instanceof Error ? err.message : 'Failed to review quarantined memories');
    } finally {
      setBusy(false);
    }
  };

  return (
    <main className="panel-grid">
      <section className="card">
        <h2>Add Memory</h2>
        <div className="notice-box">
          Memories are versioned in SQLite. ContextBuilder injects only a small relevant subset per
          task rather than dumping the entire database.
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
              <span className="muted">Session-only memory: {sessionId} (the server creates its canonical isolated scope)</span>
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
        <h2>Bounded Memory Search ({memories.length})</h2>
        <button type="button" className="btn" disabled={busy} onClick={() => void handleToggleQuarantineReview()}>
          {showQuarantined ? 'Return to current-session memories' : 'Review isolated legacy memories'}
        </button>
        {showQuarantined ? (
          <div className="field" style={{ gap: '0.5rem' }}>
            <div className="notice-box">
              Legacy ownership is unknown. Nothing is assigned automatically; enter a target session
              ID and explicitly confirm each migration.
            </div>
            <button type="button" className="btn" disabled={busy} onClick={() => void runSearch()}>
              Refresh isolated legacy memories
            </button>
          </div>
        ) : (
          <form
            className="row"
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
          <p className="muted">No active memories matched.</p>
        ) : (
          <div className="task-list">
            {memories.map((m) => (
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
                  <div className="field" style={{ marginTop: '0.35rem' }}>
                    <p className="muted">This legacy row is isolated because its session cannot be inferred. Review its content before assigning it.</p>
                    <input className="input mono" value={migrationTargets[m.id] || ''} onChange={(e) => setMigrationTargets((prev) => ({ ...prev, [m.id]: e.target.value }))} placeholder="Explicit target session ID" />
                    <label className="row"><input type="checkbox" checked={migrationConfirmed[m.id] || false} onChange={(e) => setMigrationConfirmed((prev) => ({ ...prev, [m.id]: e.target.checked }))} /> I reviewed this memory and explicitly chose the target session.</label>
                    <div className="row">
                      <button type="button" className="btn btn-primary" disabled={busy || !migrationTargets[m.id]?.trim() || !migrationConfirmed[m.id]} onClick={() => void handleMigrate(m.id)}>Migrate into selected session</button>
                      <button type="button" className="btn btn-danger" disabled={busy} onClick={() => void handleDelete(m.id)}>Delete isolated memory</button>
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
            ))}
          </div>
        )}
      </section>
    </main>
  );
}
