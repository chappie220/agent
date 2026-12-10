import { useState } from 'react';
import type { FormEvent } from 'react';
import {
  createSkill,
  deleteSkill,
  getSkill,
  rollbackSkill,
  syncSkills,
  updateSkill,
} from './api';
import type { Skill, SkillSummary } from './types';

interface SkillsPanelProps {
  skills: SkillSummary[];
  onChanged: () => Promise<void>;
  onError: (msg: string) => void;
}

export function SkillsPanel({ skills, onChanged, onError }: SkillsPanelProps) {
  const [selected, setSelected] = useState<Skill | null>(null);
  const [creating, setCreating] = useState(true);
  const [name, setName] = useState('');
  const [description, setDescription] = useState('');
  const [bodyMarkdown, setBodyMarkdown] = useState('');
  const [enabled, setEnabled] = useState(true);
  const [busy, setBusy] = useState(false);
  const [statusMsg, setStatusMsg] = useState('');

  const loadSkillDetail = async (skillName: string) => {
    setBusy(true);
    setStatusMsg('');
    onError('');
    try {
      const res = await getSkill(skillName);
      setSelected(res.skill);
      setCreating(false);
      setName(res.skill.name);
      setDescription(res.skill.description);
      setBodyMarkdown(res.skill.body_markdown);
      setEnabled(res.skill.enabled);
    } catch (err) {
      onError(err instanceof Error ? err.message : 'Failed to load skill body');
    } finally {
      setBusy(false);
    }
  };

  const startNew = () => {
    setSelected(null);
    setCreating(true);
    setName('');
    setDescription('');
    setBodyMarkdown('');
    setEnabled(true);
    setStatusMsg('');
  };

  const handleSave = async (e: FormEvent) => {
    e.preventDefault();
    if (busy) return;
    setBusy(true);
    setStatusMsg('');
    onError('');
    try {
      if (creating) {
        const res = await createSkill({
          name: name.trim().toLowerCase(),
          description: description.trim(),
          body_markdown: bodyMarkdown,
          enabled,
        });
        setSelected(res.skill);
        setCreating(false);
        setStatusMsg(`Skill ${res.skill.name} created (v${res.skill.version}).`);
      } else if (selected) {
        const res = await updateSkill(selected.name, {
          description: description.trim(),
          body_markdown: bodyMarkdown,
          enabled,
          reset_failures: false,
        });
        setSelected(res.skill);
        setStatusMsg(`Skill ${res.skill.name} saved (v${res.skill.version}).`);
      }
      await onChanged();
    } catch (err) {
      onError(err instanceof Error ? err.message : 'Failed to save skill');
    } finally {
      setBusy(false);
    }
  };

  const handleToggle = async (sk: SkillSummary) => {
    if (busy) return;
    setBusy(true);
    onError('');
    try {
      const res = await updateSkill(sk.name, { enabled: !sk.enabled });
      if (selected && selected.name === sk.name) {
        setSelected(res.skill);
        setEnabled(res.skill.enabled);
      }
      await onChanged();
    } catch (err) {
      onError(err instanceof Error ? err.message : 'Failed to toggle skill');
    } finally {
      setBusy(false);
    }
  };

  const handleRollback = async (skillName: string) => {
    if (busy) return;
    setBusy(true);
    setStatusMsg('');
    onError('');
    try {
      const res = await rollbackSkill(skillName);
      setSelected(res.skill);
      setBodyMarkdown(res.skill.body_markdown);
      setStatusMsg(`Rolled back ${res.skill.name} to previous body (now v${res.skill.version}).`);
      await onChanged();
    } catch (err) {
      onError(err instanceof Error ? err.message : 'Rollback failed');
    } finally {
      setBusy(false);
    }
  };

  const handleSync = async () => {
    if (busy) return;
    setBusy(true);
    setStatusMsg('');
    onError('');
    try {
      const res = await syncSkills();
      setStatusMsg(`Synced skills directory (${res.skills.length} total).`);
      await onChanged();
    } catch (err) {
      onError(err instanceof Error ? err.message : 'Failed to sync skills directory');
    } finally {
      setBusy(false);
    }
  };

  const handleDelete = async (skillName: string) => {
    if (busy) return;
    setBusy(true);
    setStatusMsg('');
    onError('');
    try {
      await deleteSkill(skillName);
      if (selected?.name === skillName) {
        startNew();
      }
      setStatusMsg(`Deleted skill ${skillName}.`);
      await onChanged();
    } catch (err) {
      onError(err instanceof Error ? err.message : 'Failed to delete skill');
    } finally {
      setBusy(false);
    }
  };

  return (
    <main className="panel-grid">
      <section className="card">
        <div className="task-head">
          <h2>Skills Catalog ({skills.length})</h2>
          <div className="row">
            <button type="button" className="btn" disabled={busy} onClick={() => void handleSync()}>
              Sync Dir
            </button>
            <button type="button" className="btn btn-primary" onClick={startNew}>
              + New
            </button>
          </div>
        </div>
        <div className="notice-box">
          Progressive loading: only name and description are shown to the model by default. Full
          markdown bodies load on demand via <span className="mono">load_skill</span> as low-trust
          data and cannot elevate tool permissions.
        </div>
        {skills.length === 0 ? (
          <p className="muted">No skills registered yet.</p>
        ) : (
          <div className="task-list">
            {skills.map((sk) => (
              <div
                key={sk.name}
                className={`task-item ${selected?.name === sk.name ? 'selected' : ''}`}
                onClick={() => void loadSkillDetail(sk.name)}
                role="button"
                tabIndex={0}
                onKeyDown={(ev) => {
                  if (ev.key === 'Enter' || ev.key === ' ') {
                    ev.preventDefault();
                    void loadSkillDetail(sk.name);
                  }
                }}
              >
                <div className="task-head">
                  <strong className="mono">{sk.name}</strong>
                  <span className={`badge ${sk.enabled ? 'completed' : 'paused'}`}>
                    {sk.enabled ? `v${sk.version} · on` : `v${sk.version} · off`}
                  </span>
                </div>
                <div>{sk.description}</div>
                <div className="muted mono">
                  failures={sk.failure_count}
                  {sk.source_path ? ` · ${sk.source_path}` : ''}
                </div>
                <div className="row">
                  <button
                    type="button"
                    className="btn"
                    disabled={busy}
                    onClick={(ev) => {
                      ev.stopPropagation();
                      void handleToggle(sk);
                    }}
                  >
                    {sk.enabled ? 'Disable' : 'Enable'}
                  </button>
                  <button
                    type="button"
                    className="btn btn-danger"
                    disabled={busy}
                    onClick={(ev) => {
                      ev.stopPropagation();
                      void handleDelete(sk.name);
                    }}
                  >
                    Delete
                  </button>
                </div>
              </div>
            ))}
          </div>
        )}
      </section>

      <section className="card">
        <h2>{creating ? 'Create Skill' : `Edit Skill: ${selected?.name ?? ''}`}</h2>
        {statusMsg && <div className="status-pill live">{statusMsg}</div>}
        <form className="field" style={{ gap: '0.7rem' }} onSubmit={handleSave}>
          <div className="field">
            <label htmlFor="sk-name">Slug Name (lowercase a-z, 0-9, ., _, -)</label>
            <input
              id="sk-name"
              className="input mono"
              value={name}
              onChange={(e) => setName(e.target.value)}
              placeholder="e.g. deploy-checklist"
              disabled={!creating}
              required
            />
          </div>
          <div className="field">
            <label htmlFor="sk-desc">Description (always shown in progressive metadata)</label>
            <input
              id="sk-desc"
              className="input"
              value={description}
              onChange={(e) => setDescription(e.target.value)}
              placeholder="Concise trigger description..."
              required
            />
          </div>
          <div className="field">
            <label htmlFor="sk-body">Body Markdown (loaded on demand only)</label>
            <textarea
              id="sk-body"
              className="textarea mono"
              rows={10}
              value={bodyMarkdown}
              onChange={(e) => setBodyMarkdown(e.target.value)}
              placeholder="# Procedure\n1. Inspect workspace..."
            />
          </div>
          <label className="row" style={{ cursor: 'pointer' }}>
            <input
              type="checkbox"
              checked={enabled}
              onChange={(e) => setEnabled(e.target.checked)}
            />
            <span>Skill enabled</span>
          </label>
          <div className="row">
            <button type="submit" className="btn btn-primary" disabled={busy}>
              {busy ? 'Saving...' : creating ? 'Create Skill' : 'Save New Version'}
            </button>
            {!creating && selected && selected.previous_body && (
              <button
                type="button"
                className="btn"
                disabled={busy}
                onClick={() => void handleRollback(selected.name)}
              >
                Rollback Previous Body
              </button>
            )}
          </div>
        </form>
      </section>
    </main>
  );
}
