import { useEffect, useState } from 'react';
import { api } from './api';
import type { ModelInfo, ThreadSnapshot } from './types';

interface Props {
  thread: ThreadSnapshot;
  busy: boolean;
  onSaving: (saving: boolean) => void;
  onUpdated: (thread: ThreadSnapshot) => void;
  onError: (message: string) => void;
}

export function ModelSettings({ thread, busy, onSaving, onUpdated, onError }: Props) {
  const [models, setModels] = useState<ModelInfo[]>([]);
  const [warnings, setWarnings] = useState<string[]>([]);
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  const [revision, setRevision] = useState(0);

  useEffect(() => {
    let disposed = false;
    setLoading(true);
    setModels([]);
    setWarnings([]);
    api.models(thread.id, revision > 0).then((catalog) => {
      if (!disposed) {
        setModels(catalog.models || []);
        setWarnings(catalog.warnings || []);
      }
    }).catch((error) => {
      if (!disposed) setWarnings([error.message]);
    }).finally(() => { if (!disposed) setLoading(false); });
    return () => { disposed = true; };
  }, [thread.id, revision]);

  const model = models.find((m) => m.id === thread.model);
  const efforts = model?.reasoning_efforts || [];
  const disabled = busy || loading || saving;
  const update = async (patch: { model?: string; reasoning_effort?: string }) => {
    if (disabled) return;
    setSaving(true);
    onSaving(true);
    try {
      onUpdated(await api.updateSettings(thread.id, patch));
    } catch (error: any) {
      onError(error.message);
    } finally {
      setSaving(false);
      onSaving(false);
    }
  };

  return (
    <div className="model-settings">
      <label>
        <span>Model</span>
        <select aria-label="Model" className="select-inline" value={thread.model || ''}
          disabled={disabled || models.length === 0}
          onChange={(event) => void update({ model: event.target.value, reasoning_effort: '' })}>
          <option value="">CLI default</option>
          {thread.model && !models.some((m) => m.id === thread.model) && <option value={thread.model}>{thread.model}</option>}
          {models.map((m) => <option key={m.id} value={m.id}>{m.display_name || m.id}</option>)}
        </select>
      </label>
      <label>
        <span>Think Level</span>
        <select aria-label="Think Level" className="select-inline" value={thread.reasoning_effort || ''}
          disabled={disabled || efforts.length === 0}
          onChange={(event) => void update({ reasoning_effort: event.target.value })}>
          <option value="">{efforts.length ? `Default${model?.default_reasoning_effort ? ` (${model.default_reasoning_effort})` : ''}` : 'Managed by CLI'}</option>
          {thread.reasoning_effort && !efforts.includes(thread.reasoning_effort) && <option value={thread.reasoning_effort}>{thread.reasoning_effort} (current)</option>}
          {efforts.map((level) => <option key={level} value={level}>{level === 'none' ? 'None (off)' : level}</option>)}
        </select>
      </label>
      <button className="btn sm" type="button" aria-label="Refresh models" title="Refresh available models"
        disabled={loading || saving} onClick={() => setRevision((value) => value + 1)}>↻</button>
      <span className="model-settings-status" role="status">
        {loading ? 'Loading models…' : saving ? 'Saving…' : busy ? 'Available after this turn' : !efforts.length ? 'This model has no separate Think Level option.' : 'Applies to the next turn'}
      </span>
      {warnings.length > 0 && <div className="model-settings-warning" role="status">{warnings.join(' · ')}</div>}
    </div>
  );
}
