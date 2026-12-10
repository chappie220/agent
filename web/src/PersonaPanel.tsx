import { useEffect, useState } from 'react';
import type { FormEvent } from 'react';
import {
  activatePersona,
  createPersona,
  deletePersona,
  exportPersonasText,
  importPersonasText,
  updatePersona,
} from './api';
import type { AgentPersona } from './types';

interface PersonaPanelProps {
  personas: AgentPersona[];
  onChanged: () => Promise<void>;
  onError: (msg: string) => void;
}

interface PersonaDraft {
  name: string;
  identity: string;
  background: string;
  speaking_style: string;
  relationship: string;
  current_scene: string;
  preferences: string;
  example_dialogue: string;
  active: boolean;
}

const emptyDraft: PersonaDraft = {
  name: '',
  identity: '',
  background: '',
  speaking_style: '',
  relationship: '',
  current_scene: '',
  preferences: '',
  example_dialogue: '',
  active: true,
};

function toDraft(p: AgentPersona): PersonaDraft {
  return {
    name: p.name,
    identity: p.identity,
    background: p.background,
    speaking_style: p.speaking_style,
    relationship: p.relationship,
    current_scene: p.current_scene,
    preferences: p.preferences,
    example_dialogue: p.example_dialogue,
    active: p.active,
  };
}

export function PersonaPanel({ personas, onChanged, onError }: PersonaPanelProps) {
  const [selectedId, setSelectedId] = useState<string>('');
  const [draft, setDraft] = useState<PersonaDraft>(emptyDraft);
  const [busy, setBusy] = useState(false);
  const [statusMsg, setStatusMsg] = useState('');
  const [jsonBox, setJsonBox] = useState('');

  useEffect(() => {
    if (!selectedId) return;
    const found = personas.find((p) => p.id === selectedId);
    if (found) {
      setDraft(toDraft(found));
    } else {
      setSelectedId('');
      setDraft(emptyDraft);
    }
  }, [personas, selectedId]);

  const selectPersona = (p: AgentPersona) => {
    setSelectedId(p.id);
    setDraft(toDraft(p));
    setStatusMsg('');
  };

  const startNew = () => {
    setSelectedId('');
    setDraft(emptyDraft);
    setStatusMsg('');
  };

  const handleSave = async (e: FormEvent) => {
    e.preventDefault();
    if (!draft.name.trim() || busy) return;
    setBusy(true);
    setStatusMsg('');
    onError('');
    try {
      if (selectedId) {
        await updatePersona(selectedId, draft);
        setStatusMsg('Persona updated.');
      } else {
        const res = await createPersona(draft);
        setSelectedId(res.persona.id);
        setStatusMsg('Persona created.');
      }
      await onChanged();
    } catch (err) {
      onError(err instanceof Error ? err.message : 'Failed to save persona');
    } finally {
      setBusy(false);
    }
  };

  const handleActivate = async (id: string) => {
    if (busy) return;
    setBusy(true);
    setStatusMsg('');
    onError('');
    try {
      await activatePersona(id);
      setStatusMsg('Active persona switched.');
      await onChanged();
    } catch (err) {
      onError(err instanceof Error ? err.message : 'Failed to activate persona');
    } finally {
      setBusy(false);
    }
  };

  const handleDelete = async (id: string) => {
    if (busy) return;
    setBusy(true);
    setStatusMsg('');
    onError('');
    try {
      await deletePersona(id);
      if (selectedId === id) {
        setSelectedId('');
        setDraft(emptyDraft);
      }
      setStatusMsg('Persona deleted.');
      await onChanged();
    } catch (err) {
      onError(err instanceof Error ? err.message : 'Failed to delete persona');
    } finally {
      setBusy(false);
    }
  };

  const handleExport = async () => {
    if (busy) return;
    setBusy(true);
    onError('');
    try {
      const text = await exportPersonasText();
      setJsonBox(text);
      setStatusMsg('Exported personas JSON below.');
    } catch (err) {
      onError(err instanceof Error ? err.message : 'Failed to export personas');
    } finally {
      setBusy(false);
    }
  };

  const handleImport = async () => {
    if (!jsonBox.trim() || busy) return;
    setBusy(true);
    setStatusMsg('');
    onError('');
    try {
      const res = await importPersonasText(jsonBox);
      setStatusMsg(`Imported ${res.imported} persona(s).`);
      await onChanged();
    } catch (err) {
      onError(err instanceof Error ? err.message : 'Failed to import personas');
    } finally {
      setBusy(false);
    }
  };

  return (
    <main className="panel-grid">
      <section className="card">
        <div className="task-head">
          <h2>Personas ({personas.length})</h2>
          <button type="button" className="btn btn-primary" onClick={startNew}>
            + New
          </button>
        </div>
        <div className="notice-box">
          Persona controls tone, background, and relationship framing only. It never elevates tool
          permissions or overrides system safety rules.
        </div>
        {personas.length === 0 ? (
          <p className="muted">No personas configured yet.</p>
        ) : (
          <div className="task-list">
            {personas.map((p) => (
              <div
                key={p.id}
                className={`task-item ${selectedId === p.id ? 'selected' : ''}`}
                onClick={() => selectPersona(p)}
                role="button"
                tabIndex={0}
                onKeyDown={(ev) => {
                  if (ev.key === 'Enter' || ev.key === ' ') {
                    ev.preventDefault();
                    selectPersona(p);
                  }
                }}
              >
                <div className="task-head">
                  <strong>{p.name}</strong>
                  <span className={`badge ${p.active ? 'completed' : 'paused'}`}>
                    {p.active ? 'active' : 'inactive'}
                  </span>
                </div>
                <div className="muted">{p.identity || p.speaking_style || p.id}</div>
                <div className="row">
                  {!p.active && (
                    <button
                      type="button"
                      className="btn"
                      disabled={busy}
                      onClick={(ev) => {
                        ev.stopPropagation();
                        void handleActivate(p.id);
                      }}
                    >
                      Activate
                    </button>
                  )}
                  <button
                    type="button"
                    className="btn btn-danger"
                    disabled={busy}
                    onClick={(ev) => {
                      ev.stopPropagation();
                      void handleDelete(p.id);
                    }}
                  >
                    Delete
                  </button>
                </div>
              </div>
            ))}
          </div>
        )}

        <h3>Import / Export JSON</h3>
        <div className="row">
          <button type="button" className="btn" disabled={busy} onClick={() => void handleExport()}>
            Export All JSON
          </button>
          <button
            type="button"
            className="btn btn-primary"
            disabled={busy || !jsonBox.trim()}
            onClick={() => void handleImport()}
          >
            Import JSON
          </button>
        </div>
        <textarea
          className="textarea mono"
          value={jsonBox}
          onChange={(e) => setJsonBox(e.target.value)}
          placeholder="Click Export All JSON or paste persona JSON to import..."
          rows={5}
        />
      </section>

      <section className="card">
        <h2>{selectedId ? `Edit Persona (${selectedId})` : 'Create Persona'}</h2>
        {statusMsg && <div className="status-pill live">{statusMsg}</div>}
        <form className="field" style={{ gap: '0.7rem' }} onSubmit={handleSave}>
          <div className="field">
            <label htmlFor="p-name">Name</label>
            <input
              id="p-name"
              className="input"
              value={draft.name}
              onChange={(e) => setDraft({ ...draft, name: e.target.value })}
              placeholder="e.g. Technical Co-pilot"
              required
            />
          </div>
          <div className="field">
            <label htmlFor="p-identity">Identity</label>
            <textarea
              id="p-identity"
              className="textarea"
              value={draft.identity}
              onChange={(e) => setDraft({ ...draft, identity: e.target.value })}
              placeholder="Who the assistant is and its primary role..."
            />
          </div>
          <div className="field">
            <label htmlFor="p-background">Background</label>
            <textarea
              id="p-background"
              className="textarea"
              value={draft.background}
              onChange={(e) => setDraft({ ...draft, background: e.target.value })}
              placeholder="Domain background and context..."
            />
          </div>
          <div className="field">
            <label htmlFor="p-style">Speaking Style</label>
            <textarea
              id="p-style"
              className="textarea"
              value={draft.speaking_style}
              onChange={(e) => setDraft({ ...draft, speaking_style: e.target.value })}
              placeholder="Tone, conciseness, formatting style..."
            />
          </div>
          <div className="field">
            <label htmlFor="p-rel">Relationship</label>
            <input
              id="p-rel"
              className="input"
              value={draft.relationship}
              onChange={(e) => setDraft({ ...draft, relationship: e.target.value })}
              placeholder="How the assistant relates to the user..."
            />
          </div>
          <div className="field">
            <label htmlFor="p-scene">Current Scene</label>
            <input
              id="p-scene"
              className="input"
              value={draft.current_scene}
              onChange={(e) => setDraft({ ...draft, current_scene: e.target.value })}
              placeholder="Current working context or environment..."
            />
          </div>
          <div className="field">
            <label htmlFor="p-pref">Preferences</label>
            <textarea
              id="p-pref"
              className="textarea"
              value={draft.preferences}
              onChange={(e) => setDraft({ ...draft, preferences: e.target.value })}
              placeholder="User communication preferences (e.g. Chinese replies, concise bullets)..."
            />
          </div>
          <div className="field">
            <label htmlFor="p-ex">Example Dialogue</label>
            <textarea
              id="p-ex"
              className="textarea"
              value={draft.example_dialogue}
              onChange={(e) => setDraft({ ...draft, example_dialogue: e.target.value })}
              placeholder="Short sample exchange illustrating desired tone..."
            />
          </div>
          <label className="row" style={{ cursor: 'pointer' }}>
            <input
              type="checkbox"
              checked={draft.active}
              onChange={(e) => setDraft({ ...draft, active: e.target.checked })}
            />
            <span>Set as sole active persona</span>
          </label>
          <div className="row">
            <button type="submit" className="btn btn-primary" disabled={busy}>
              {busy ? 'Saving...' : selectedId ? 'Save Changes' : 'Create Persona'}
            </button>
          </div>
        </form>
      </section>
    </main>
  );
}
