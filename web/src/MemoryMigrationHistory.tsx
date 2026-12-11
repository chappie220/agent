import type { MemoryMigrationRecord } from './types';

interface Props {
  migrations: MemoryMigrationRecord[];
  migrationsTotal: number;
  historyOffset: number;
  historyHasMore: boolean;
  pageSize: number;
  busy: boolean;
  validSessionIds: string[];
  reassignTargets: Record<string, string>;
  onPage: (offset: number) => void;
  onUndo: (migration: MemoryMigrationRecord) => void;
  onReassign: (migration: MemoryMigrationRecord) => void;
  onReassignTarget: (id: string, target: string) => void;
}

export function MemoryMigrationHistory({
  migrations, migrationsTotal, historyOffset, historyHasMore, pageSize, busy,
  validSessionIds, reassignTargets, onPage, onUndo, onReassign, onReassignTarget,
}: Props) {
  return (
    <div style={{ marginTop: '1.25rem' }}>
      <h3>Legacy Migration History ({migrationsTotal})</h3>
      {(historyOffset > 0 || historyHasMore) && (
        <div className="row">
          <button type="button" className="btn" disabled={busy || historyOffset === 0}
            onClick={() => void onPage(Math.max(0, historyOffset - pageSize))}>
            Newer migrations
          </button>
          <button type="button" className="btn" disabled={busy || !historyHasMore}
            onClick={() => void onPage(historyOffset + pageSize)}>
            Older migrations
          </button>
        </div>
      )}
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
                    onClick={() => void onUndo(mig)}
                  >
                    Undo to Quarantine
                  </button>
                  <select
                    className="input mono"
                    style={{ maxWidth: '200px' }}
                    value={reassignTargets[mig.id] || ''}
                    onChange={(e) =>
                      onReassignTarget(mig.id, e.target.value)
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
                    onClick={() => void onReassign(mig)}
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
  );
}
