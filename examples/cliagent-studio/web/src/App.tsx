import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { api } from './api';
import { ModelSettings } from './ModelSettings';
import type {
  DriverEntry,
  GitStatusSummary,
  InspectReport,
  Project,
  StoredEvent,
  ThreadSnapshot,
} from './types';

interface TurnView {
  turnId: string;
  pid?: number;
  model?: string;
  reusedProcess?: boolean;
  startupPhases: string[];
  controls: { id: string; label: string; text?: string }[];
  reasoning: string;
  text: string;
  plan: { id?: string; content: string; status: string }[];
  tools: Map<string, { callId: string; name: string; source: string; status: string; input?: string; output?: string; error?: string }>;
  decisions: Map<string, { requestId: string; kind: string; toolName: string; title: string; description?: string; input?: string; enforcement: string; status: string; outcome?: string; message?: string; expiresAt?: string }>;
  terminal?: any;
  lastSeq: number;
}

type TimelineItem =
  | { kind: 'user'; id: string; text: string; timestamp: string }
  | { kind: 'turn'; turn: TurnView };

function groupTimeline(events: StoredEvent[]): TimelineItem[] {
  const items: TimelineItem[] = [];
  const turnMap = new Map<string, TurnView>();

  const getTurn = (turnId: string): TurnView => {
    let t = turnMap.get(turnId);
    if (!t) {
      t = {
        turnId,
        startupPhases: [],
        controls: [],
        reasoning: '',
        text: '',
        plan: [],
        tools: new Map(),
        decisions: new Map(),
        lastSeq: 0,
      };
      turnMap.set(turnId, t);
      items.push({ kind: 'turn', turn: t });
    }
    return t;
  };

  for (const ev of events) {
    if (ev.type === 'user.prompt') {
      items.push({
        kind: 'user',
        id: ev.id,
        text: ev.payload?.text ?? '',
        timestamp: ev.timestamp,
      });
      continue;
    }
    const turn = getTurn(ev.turn_id || 'turn-default');
    turn.lastSeq = Math.max(turn.lastSeq, ev.seq || 0);
    const p = ev.payload || {};

    switch (ev.type) {
      case 'turn.control':
        turn.controls.push({
          id: ev.id,
          label: p.action === 'steer' ? `Steer accepted · ${p.priority}` : `${p.mode === 'hard' ? 'Hard kill' : 'Soft stop'} requested`,
          text: p.text,
        });
        break;
      case 'startup.phase':
        turn.startupPhases.push(`${p.phase}: ${p.message || ''}`);
        break;
      case 'turn.started':
        turn.pid = p.pid || turn.pid;
        turn.model = p.model || turn.model;
        turn.reusedProcess = Boolean(p.reused_process);
        break;
      case 'reasoning.delta':
        turn.reasoning += p.delta || '';
        break;
      case 'text.delta':
        turn.text += p.delta || '';
        break;
      case 'message.completed':
        if (!turn.text && p.text) turn.text = p.text;
        break;
      case 'plan.updated':
        if (Array.isArray(p.items)) turn.plan = p.items;
        break;
      case 'tool_call.started':
        turn.tools.set(p.call_id, {
          callId: p.call_id,
          name: p.name || 'tool',
          source: p.source || 'cli',
          status: 'running',
          input: p.input ? JSON.stringify(p.input, null, 2) : undefined,
        });
        break;
      case 'tool_call.updated': {
        const cur = turn.tools.get(p.call_id);
        if (cur && p.output_delta) cur.output = (cur.output || '') + p.output_delta;
        break;
      }
      case 'tool_call.finished': {
        const cur: { callId: string; name: string; source: string; status: string; input?: string; output?: string; error?: string } =
          turn.tools.get(p.call_id) || {
            callId: p.call_id,
            name: p.name || 'tool',
            source: p.source || 'cli',
            status: p.status || 'completed',
          };
        cur.status = p.status || 'completed';
        if (p.output !== undefined) {
          cur.output = typeof p.output === 'string' ? p.output : JSON.stringify(p.output, null, 2);
        }
        if (p.error) cur.error = p.error;
        turn.tools.set(p.call_id, cur);
        break;
      }
      case 'decision.requested': {
        const req = p.request || {};
        turn.decisions.set(req.request_id, {
          requestId: req.request_id,
          kind: req.kind || 'permission',
          toolName: req.tool_name || '',
          title: req.title || 'Approval required',
          description: req.description,
          input: req.input ? JSON.stringify(req.input, null, 2) : undefined,
          enforcement: p.enforcement || 'native',
          status: 'pending',
          expiresAt: p.expires_at,
        });
        break;
      }
      case 'decision.resolved': {
        const cur = turn.decisions.get(p.request_id);
        if (cur) {
          cur.status = p.status || 'resolved';
          cur.outcome = p.response?.outcome;
          cur.message = p.response?.message;
        }
        break;
      }
      case 'turn.terminal':
        turn.terminal = p;
        break;
    }
  }

  return items;
}

export function App() {
  const [projects, setProjects] = useState<Project[]>([]);
  const [threads, setThreads] = useState<ThreadSnapshot[]>([]);
  const [drivers, setDrivers] = useState<DriverEntry[]>([]);
  const [activeId, setActiveId] = useState<string>('');
  const [activeThread, setActiveThread] = useState<ThreadSnapshot | null>(null);
  const [gitDiff, setGitDiff] = useState<GitStatusSummary | null>(null);
  const [inspectorTab, setInspectorTab] = useState<'diff' | 'tools' | 'telemetry'>('diff');
  const [showInspector, setShowInspector] = useState(true);
  const [prompt, setPrompt] = useState('');
  const [steerPriority, setSteerPriority] = useState<'now' | 'next' | 'later'>('next');
  const [pendingControl, setPendingControl] = useState('');
  const controlInFlight = useRef(false);
  const [errorMsg, setErrorMsg] = useState('');
  const [hitlNotes, setHitlNotes] = useState<Record<string, string>>({});

  // Modals
  const [showNewThread, setShowNewThread] = useState(false);
  const [showInspect, setShowInspect] = useState(false);
  const [inspectReports, setInspectReports] = useState<InspectReport[]>([]);
  const [inspectLoading, setInspectLoading] = useState(false);

  // New Thread form state
  const [ntProject, setNtProject] = useState('');
  const [ntDriver, setNtDriver] = useState('demo-studio');
  const [ntTitle, setNtTitle] = useState('');
  const [ntPerm, setNtPerm] = useState('supervised');
  const [ntWorktree, setNtWorktree] = useState(false);
  const [ntHostTools, setNtHostTools] = useState(true);
  const [ntTrpcRunner, setNtTrpcRunner] = useState(false);

  const timelineEndRef = useRef<HTMLDivElement>(null);

  const loadBootstrap = useCallback(async () => {
    try {
      const data = await api.bootstrap();
      setProjects(data.projects || []);
      setThreads(data.threads || []);
      setDrivers(data.drivers || []);
      if (data.projects?.length && !ntProject) {
        setNtProject(data.projects[0].id);
      }
      if (data.threads?.length && !activeId) {
        setActiveId(data.threads[0].id);
      }
    } catch (e: any) {
      setErrorMsg(e.message);
    }
  }, [activeId, ntProject]);

  useEffect(() => {
    loadBootstrap();
  }, [loadBootstrap]);

  const refreshGitDiff = useCallback(async (id: string) => {
    if (!id) return;
    try {
      const diff = await api.gitDiff(id);
      setGitDiff(diff);
    } catch {
      setGitDiff(null);
    }
  }, []);

  // Live SSE subscription for the active thread.
  useEffect(() => {
    if (!activeId) {
      setActiveThread(null);
      return;
    }
    let closed = false;
    api
      .getThread(activeId)
      .then((snap) => {
        if (!closed) {
          setActiveThread(snap);
          refreshGitDiff(activeId);
        }
      })
      .catch((e) => setErrorMsg(e.message));

    const es = new EventSource(`/api/threads/${activeId}/events`);
    es.onmessage = (evt) => {
      if (closed) return;
      try {
        const msg = JSON.parse(evt.data);
        if (msg.kind === 'thread_updated' && msg.thread) {
          setActiveThread(msg.thread);
          setThreads((prev) => prev.map((t) => (t.id === msg.thread.id ? msg.thread : t)));
          if (msg.thread.status === 'idle') {
            refreshGitDiff(activeId);
          }
        } else if (msg.kind === 'event' && msg.event) {
          setActiveThread((prev) => {
            if (!prev) return prev;
            const events = prev.events ?? [];
            if (events.some((e) => e.id === msg.event.id)) return prev;
            return { ...prev, events: [...events, msg.event] };
          });
        }
      } catch {
        // ignore parse noise
      }
    };
    return () => {
      closed = true;
      es.close();
    };
  }, [activeId, refreshGitDiff]);

  useEffect(() => {
    timelineEndRef.current?.scrollIntoView({ behavior: 'smooth' });
  }, [activeThread?.events?.length]);

  const timeline = useMemo(() => groupTimeline(activeThread?.events || []), [activeThread?.events]);

  const handleCreateThread = async (e: React.FormEvent) => {
    e.preventDefault();
    setErrorMsg('');
    try {
      const created = await api.createThread({
        project_id: ntProject || projects[0]?.id,
        title: ntTitle.trim() || undefined,
        driver_id: ntDriver,
        permission_mode: ntPerm,
        create_worktree: ntWorktree,
        enable_host_tools: ntHostTools,
        use_trpc_runner: ntTrpcRunner,
      });
      setThreads((prev) => [created, ...prev]);
      setActiveId(created.id);
      setActiveThread(created);
      setNtTitle('');
      setShowNewThread(false);
    } catch (err: any) {
      setErrorMsg(err.message);
    }
  };

  const isRunning = activeThread?.status === 'running' || activeThread?.status === 'awaiting_approval';
  const currentTurn = timeline.find((item) => item.kind === 'turn' && item.turn.turnId === activeThread?.active_turn_id);
  const controlAvailable = Boolean(!activeThread?.use_trpc_runner && currentTurn?.kind === 'turn' && currentTurn.turn.pid && !currentTurn.turn.terminal);
  const canSteer = controlAvailable && activeThread?.capabilities?.turn?.steer;
  const effectivePriority = steerPriority === 'now' && !activeThread?.capabilities?.turn?.priority_now ? 'next' : steerPriority;

  useEffect(() => {
    setSteerPriority('next');
  }, [activeId]);

  const handleSendOrSteer = async (overrideText?: string) => {
    const text = (overrideText ?? prompt).trim();
    if (!text || !activeThread || controlInFlight.current || (isRunning && !canSteer)) return;
    controlInFlight.current = true;
    setPendingControl('send');
    setErrorMsg('');
    try {
      if (isRunning) {
        await api.steer(activeThread.id, text, effectivePriority);
      } else {
        await api.sendPrompt(activeThread.id, text);
      }
      if (overrideText === undefined) setPrompt('');
    } catch (err: any) {
      setErrorMsg(err.message);
    } finally {
      controlInFlight.current = false;
      setPendingControl('');
    }
  };

  const handleCancel = async (mode: 'soft' | 'hard') => {
    if (!activeThread || controlInFlight.current || activeThread.use_trpc_runner || !activeThread.active_turn_id) return;
    controlInFlight.current = true;
    setPendingControl(mode);
    setErrorMsg('');
    try {
      await api.cancel(activeThread.id, mode);
    } catch (err: any) {
      setErrorMsg(err.message);
    } finally {
      controlInFlight.current = false;
      setPendingControl('');
    }
  };

  const openInspectModal = async () => {
    setShowInspect(true);
    setInspectLoading(true);
    try {
      const res = await api.inspect();
      setInspectReports(res.reports || []);
    } catch (err: any) {
      setErrorMsg(err.message);
    } finally {
      setInspectLoading(false);
    }
  };

  return (
    <div className={`app-shell ${showInspector ? '' : 'inspector-collapsed'}`}>
      {/* LEFT SIDEBAR */}
      <aside className="sidebar">
        <div className="brand-bar">
          <div className="brand-title">
            <span className="brand-dot">&gt;_</span>
            <span>CLI Agent Studio</span>
          </div>
          <span className="pill accent">v2 Engine</span>
        </div>

        <div className="sidebar-actions">
          <button className="btn primary full" onClick={() => setShowNewThread(true)}>
            + New Thread
          </button>
        </div>

        <div className="sidebar-scroll">
          <div className="section-label">
            <span>Projects ({projects.length})</span>
          </div>
          {projects.map((p) => (
            <div key={p.id} style={{ padding: '4px 10px 8px', fontSize: 12, color: 'var(--text-secondary)' }}>
              <div style={{ color: 'var(--text-primary)', fontWeight: 550 }}>{p.name}</div>
              <div className="mono" style={{ fontSize: 11, opacity: 0.75, overflow: 'hidden', textOverflow: 'ellipsis' }}>
                {p.is_git_repo ? `git:${p.branch}` : 'dir'} · {p.path}
              </div>
            </div>
          ))}

          <div className="section-label">
            <span>Threads ({threads.length})</span>
          </div>
          {threads.length === 0 && (
            <div style={{ padding: '12px 10px', color: 'var(--text-muted)', fontSize: 12 }}>
              No threads yet. Click <strong>+ New Thread</strong> to launch Claude, Codex, ACP, or the interactive Demo driver.
            </div>
          )}
          {threads.map((t) => (
            <div
              key={t.id}
              className={`thread-row ${t.id === activeId ? 'active' : ''}`}
              onClick={() => setActiveId(t.id)}
            >
              <div className="thread-row-top">
                <span className={`status-dot ${t.status}`} />
                <span className="thread-title">{t.title}</span>
              </div>
              <div className="thread-meta">
                <span className="pill">{t.driver_id}</span>
                {t.active_pid > 0 && <span className="pill green">PID {t.active_pid}</span>}
                {t.is_worktree && <span className="pill cyan">worktree</span>}
                {t.use_trpc_runner && <span className="pill accent">trpc-runner</span>}
              </div>
            </div>
          ))}
        </div>

        <div className="sidebar-footer">
          <button className="btn full" onClick={openInspectModal}>
            Driver Diagnostics (engine.Inspect)
          </button>
        </div>
      </aside>

      {/* CENTER WORKSPACE */}
      <main className="main-stage">
        {activeThread ? (
          <>
            <header className="thread-header">
              <div className="header-left">
                <span className={`status-dot ${activeThread.status}`} />
                <strong style={{ fontSize: 14 }}>{activeThread.title}</strong>
                <span className="pill accent">{activeThread.driver_id}</span>
                {activeThread.branch && <span className="pill cyan">{activeThread.branch}</span>}
                {activeThread.active_pid > 0 ? (
                  <span className="pill green" title="Resident CLI child process PID">
                    PID {activeThread.active_pid}
                  </span>
                ) : (
                  <span className="pill">No Resident PID</span>
                )}
                {activeThread.checkpoint && (
                  <span className="pill green" title={activeThread.checkpoint.provider_session_id}>
                    Checkpoint Ready
                  </span>
                )}
              </div>

              <div className="header-right">
                <select
                  className="select-inline"
                  value={activeThread.permission_mode}
                  disabled={!activeThread.capabilities?.context?.hot_switch_perm_mode}
                  title={
                    activeThread.capabilities?.context?.hot_switch_perm_mode
                      ? 'Hot-switch permission mode via HotController'
                      : 'Hot-switch permission unsupported (Fail-Closed)'
                  }
                  onChange={async (e) => {
                    try {
                      await api.updateSettings(activeThread.id, { permission_mode: e.target.value });
                    } catch (err: any) {
                      setErrorMsg(err.message);
                    }
                  }}
                >
                  <option value="supervised">Supervised</option>
                  <option value="accept_edits">Auto-Accept Edits</option>
                  <option value="plan">Plan Mode</option>
                  <option value="full_access">Full Access</option>
                </select>

                <button
                  className="btn sm"
                  title="Kill resident CLI process while retaining external Checkpoint to test recovery on next turn"
                  disabled={activeThread.active_pid === 0}
                  onClick={async () => {
                    try {
                      await api.killProcess(activeThread.id);
                    } catch (err: any) {
                      setErrorMsg(err.message);
                    }
                  }}
                >
                  Kill PID
                </button>

                <button
                  className="btn sm"
                  title="Fork thread from current Checkpoint"
                  disabled={!activeThread.checkpoint || !activeThread.capabilities?.session?.fork}
                  onClick={async () => {
                    try {
                      const forked = await api.forkThread(activeThread.id);
                      setThreads((prev) => [forked, ...prev]);
                      setActiveId(forked.id);
                    } catch (err: any) {
                      setErrorMsg(err.message);
                    }
                  }}
                >
                  Fork
                </button>

                <button className="btn sm" onClick={() => setShowInspector((v) => !v)}>
                  {showInspector ? 'Hide Inspector' : 'Inspector'}
                </button>
              </div>
            </header>

            {errorMsg && (
              <div style={{ padding: '8px 18px 0' }}>
                <div className="error-toast">
                  <span>{errorMsg}</span>
                  <button className="btn sm" onClick={() => setErrorMsg('')}>
                    Dismiss
                  </button>
                </div>
              </div>
            )}

            <section className="timeline">
              {timeline.length === 0 && (
                <div className="empty-state">
                  <h3 style={{ marginTop: 0 }}>Ready in {activeThread.work_dir}</h3>
                  <p style={{ color: 'var(--text-secondary)', marginBottom: 14 }}>
                    Driver: <strong>{activeThread.driver_id}</strong> · Permission:{' '}
                    <strong>{activeThread.permission_mode}</strong> · Loopback MCP Host Tools:{' '}
                    <strong>{activeThread.enable_host_tools ? 'Enabled' : 'Disabled'}</strong>
                  </p>
                  <p style={{ color: 'var(--text-muted)', fontSize: 12 }}>
                    Every turn emits a single strictly monotonic <code>Seq</code> event stream reduced into a canonical{' '}
                    <code>Result</code> with externalized <code>Checkpoint</code>.
                  </p>
                </div>
              )}

              {timeline.map((item) => {
                if (item.kind === 'user') {
                  return (
                    <div key={item.id} className="msg-user">
                      {item.text}
                    </div>
                  );
                }
                const t = item.turn;
                return (
                  <div key={t.turnId} className="turn-block">
                    <div className="turn-banner">
                      <div style={{ display: 'flex', gap: 6, alignItems: 'center', flexWrap: 'wrap' }}>
                        <span className="mono">{t.turnId}</span>
                        {t.pid && <span className="pill green">PID {t.pid}</span>}
                        {t.reusedProcess && <span className="pill cyan">Reused Resident Process</span>}
                        {t.model && <span className="pill">{t.model}</span>}
                      </div>
                      <span className="mono">Last Seq #{t.lastSeq}</span>
                    </div>

                    {t.controls.map((control) => (
                      <div key={control.id} className="turn-control-receipt" style={{ padding: '8px 0' }}>
                        <span className="pill cyan">{control.label}</span>
                        {control.text && <div style={{ marginTop: 6, whiteSpace: 'pre-wrap' }}>{control.text}</div>}
                      </div>
                    ))}

                    {t.reasoning && <div className="reasoning-box">{t.reasoning}</div>}

                    {t.plan.length > 0 && (
                      <div className="plan-box">
                        <strong style={{ fontSize: 11, color: 'var(--text-muted)', textTransform: 'uppercase' }}>
                          Execution Plan
                        </strong>
                        {t.plan.map((st, idx) => (
                          <div key={idx} style={{ display: 'flex', gap: 8 }}>
                            <span>{st.status === 'completed' ? '✓' : st.status === 'in_progress' ? '▸' : '○'}</span>
                            <span style={{ color: st.status === 'completed' ? 'var(--text-secondary)' : 'var(--text-primary)' }}>
                              {st.content}
                            </span>
                          </div>
                        ))}
                      </div>
                    )}

                    {Array.from(t.tools.values()).map((tc) => (
                      <div key={tc.callId} className="tool-card">
                        <div className="tool-card-head">
                          <div style={{ display: 'flex', gap: 6, alignItems: 'center' }}>
                            <span className={`pill ${tc.source === 'host_mcp' ? 'cyan' : ''}`}>
                              {tc.source === 'host_mcp' ? 'Host Loopback MCP' : 'CLI Tool'}
                            </span>
                            <strong>{tc.name}</strong>
                          </div>
                          <span
                            className={`pill ${
                              tc.status === 'completed'
                                ? 'green'
                                : tc.status === 'running'
                                  ? 'accent'
                                  : 'red'
                            }`}
                          >
                            {tc.status}
                          </span>
                        </div>
                        {tc.input && <div className="tool-io">in: {tc.input}</div>}
                        {tc.output && <div className="tool-io">out: {tc.output}</div>}
                        {tc.error && (
                          <div className="tool-io" style={{ color: '#fca5a5' }}>
                            err: {tc.error}
                          </div>
                        )}
                      </div>
                    ))}

                    {Array.from(t.decisions.values()).map((dec) => (
                      <div key={dec.requestId} className={`hitl-card ${dec.status !== 'pending' ? 'resolved' : ''}`}>
                        <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: 8 }}>
                          <div>
                            <span className="pill amber" style={{ marginRight: 6 }}>
                              HITL · {dec.kind}
                            </span>
                            <strong>{dec.title}</strong>
                          </div>
                          <span className="pill">{dec.status === 'pending' ? 'ActiveTimeout Paused' : dec.status}</span>
                        </div>
                        {dec.description && (
                          <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>{dec.description}</div>
                        )}
                        {dec.input && <div className="tool-io">{dec.input}</div>}
                        {dec.status === 'pending' ? (
                          <div className="hitl-actions">
                            <input
                              className="text-input"
                              style={{ flex: 1, minWidth: 160 }}
                              placeholder="Optional note / feedback..."
                              value={hitlNotes[dec.requestId] || ''}
                              onChange={(e) =>
                                setHitlNotes((prev) => ({ ...prev, [dec.requestId]: e.target.value }))
                              }
                            />
                            <button
                              className="btn success"
                              onClick={() =>
                                api.respondDecision(
                                  activeThread.id,
                                  dec.requestId,
                                  'allow',
                                  hitlNotes[dec.requestId] || 'Approved in Studio'
                                )
                              }
                            >
                              Approve
                            </button>
                            <button
                              className="btn danger"
                              onClick={() =>
                                api.respondDecision(
                                  activeThread.id,
                                  dec.requestId,
                                  'deny',
                                  hitlNotes[dec.requestId] || 'Denied in Studio'
                                )
                              }
                            >
                              Deny
                            </button>
                          </div>
                        ) : (
                          <div className="mono" style={{ color: 'var(--text-secondary)' }}>
                            Resolved: <strong>{dec.outcome}</strong> {dec.message ? `— ${dec.message}` : ''}
                          </div>
                        )}
                      </div>
                    ))}

                    {t.text && <div className="assistant-text">{t.text}</div>}

                    {t.terminal && (
                      <div className="terminal-strip">
                        <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap', alignItems: 'center' }}>
                          <span
                            className={`pill ${
                              t.terminal.status === 'completed'
                                ? 'green'
                                : t.terminal.status === 'interrupted'
                                  ? 'amber'
                                  : 'red'
                            }`}
                          >
                            {t.terminal.status}
                          </span>
                          <span
                            className={`pill ${
                              t.terminal.disposition === 'reusable' ? 'green' : 'red'
                            }`}
                          >
                            disposition: {t.terminal.disposition}
                          </span>
                          {t.terminal.prompt_dropped && <span className="pill red">prompt_dropped</span>}
                          {t.terminal.checkpoint && (
                            <span className="pill cyan">
                              cp: {t.terminal.checkpoint.provider_session_id}
                            </span>
                          )}
                        </div>
                        {t.terminal.failure && (
                          <span className="mono" style={{ color: '#fca5a5' }}>
                            [{t.terminal.failure.kind}] {t.terminal.failure.message}
                          </span>
                        )}
                      </div>
                    )}
                  </div>
                );
              })}
              <div ref={timelineEndRef} />
            </section>

            {/* COMPOSER */}
            <footer className="composer">
              <ModelSettings key={activeThread.id} thread={activeThread} busy={Boolean(isRunning || pendingControl)}
                onSaving={(saving) => { controlInFlight.current = saving; setPendingControl(saving ? 'settings' : ''); }}
                onUpdated={(updated) => {
                  setActiveThread((current) => current?.id === updated.id ? updated : current);
                  setThreads((current) => current.map((thread) => thread.id === updated.id ? updated : thread));
                }}
                onError={setErrorMsg} />
              {activeThread.driver_id === 'demo-studio' && !isRunning && (
                <div className="quick-chips">
                  <button
                    className="chip"
                    onClick={() => handleSendOrSteer('Generate code file and verify Loopback MCP HostTool')}
                  >
                    Run HostTool + Edit File (Diff)
                  </button>
                  <button
                    className="chip"
                    onClick={() => handleSendOrSteer('Trigger HITL approval before running command')}
                  >
                    Trigger HITL Approval
                  </button>
                  <button
                    className="chip"
                    onClick={() => handleSendOrSteer('Start long task to test Steer and Soft Cancel')}
                  >
                    Long Task (Steer / Soft Cancel)
                  </button>
                  <button
                    className="chip"
                    onClick={() => handleSendOrSteer('Simulate crash mid-tool to verify auto-closure')}
                  >
                    Simulate Crash (Auto-Close)
                  </button>
                </div>
              )}

              <div className="composer-row">
                <textarea
                  className="composer-input"
                  rows={2}
                  disabled={Boolean(pendingControl) || (isRunning && !canSteer)}
                  placeholder={
                    isRunning
                      ? canSteer
                        ? 'Turn is running — type a Steer message to redirect mid-turn...'
                        : 'Turn is running; steering is unavailable.'
                      : `Message ${activeThread.driver_id} (Enter to send, Shift+Enter for newline)...`
                  }
                  value={prompt}
                  onChange={(e) => setPrompt(e.target.value)}
                  onKeyDown={(e) => {
                    if (e.key === 'Enter' && !e.shiftKey && !e.nativeEvent.isComposing) {
                      e.preventDefault();
                      handleSendOrSteer();
                    }
                  }}
                />

                {isRunning ? (
                  <div style={{ display: 'flex', gap: 6, alignItems: 'center' }}>
                    {!activeThread.use_trpc_runner && activeThread.capabilities?.turn?.steer && (
                      <>
                        <select
                          className="select-inline"
                          aria-label="Steer priority"
                          disabled={!canSteer || Boolean(pendingControl)}
                          value={effectivePriority}
                          onChange={(e) => setSteerPriority(e.target.value as any)}
                        >
                          <option value="now" disabled={!activeThread.capabilities?.turn?.priority_now}>
                            now · immediately
                          </option>
                          <option value="next">next · next step (default)</option>
                          <option value="later">later · after queued work</option>
                        </select>
                        <button className="btn primary" disabled={!canSteer || !prompt.trim() || Boolean(pendingControl)} onClick={() => handleSendOrSteer()}>
                          Steer
                        </button>
                      </>
                    )}
                    <button
                      className="btn"
                      disabled={!controlAvailable || !activeThread.capabilities?.turn?.soft_cancel || Boolean(pendingControl)}
                      title="Cooperatively stop this turn and keep the resident process available"
                      onClick={() => handleCancel('soft')}
                    >
                      {pendingControl === 'soft' ? 'Stopping…' : 'Soft Stop'}
                    </button>
                    <button className="btn danger" disabled={activeThread.use_trpc_runner || !activeThread.active_turn_id || Boolean(pendingControl)} onClick={() => handleCancel('hard')}>
                      Hard Kill
                    </button>
                  </div>
                ) : (
                  <button className="btn primary" disabled={!prompt.trim() || Boolean(pendingControl)} style={{ height: 44 }} onClick={() => handleSendOrSteer()}>
                    Send
                  </button>
                )}
              </div>
              {isRunning && (
                <div style={{ marginTop: 8, fontSize: 12, color: 'var(--text-muted)' }}>
                  {activeThread.use_trpc_runner
                    ? 'Runner mode does not expose live turn controls. Use direct Engine mode for Steer and Soft Stop.'
                    : !controlAvailable
                      ? 'Waiting for the turn to start; Steer and Soft Stop become available once it is running.'
                      : activeThread.capabilities?.turn?.steer
                        ? `Steer redirects this turn; Soft Stop requests a graceful stop.${activeThread.driver_id === 'codex' ? ' Codex does not distinguish next and later priorities.' : ''}`
                        : 'This agent does not support Steer. Soft Stop can end the current turn before you send another message.'}
                </div>
              )}
            </footer>
          </>
        ) : (
          <div className="timeline">
            <div className="empty-state">
              <h2 style={{ marginTop: 0 }}>CLI Agent Studio</h2>
              <p style={{ color: 'var(--text-secondary)' }}>
                Local Coding Agent Control Plane powered by <code>trpc-agent-go/agent/cliagent/engine</code>.
              </p>
              <button className="btn primary" onClick={() => setShowNewThread(true)}>
                + Create Your First Thread
              </button>
            </div>
          </div>
        )}
      </main>

      {/* RIGHT INSPECTOR DRAWER */}
      {showInspector && (
        <aside className="inspector">
          <div className="inspector-tabs">
            <button
              className={`tab-btn ${inspectorTab === 'diff' ? 'active' : ''}`}
              onClick={() => {
                setInspectorTab('diff');
                if (activeId) refreshGitDiff(activeId);
              }}
            >
              Git Diff ({gitDiff?.files?.length || 0})
            </button>
            <button
              className={`tab-btn ${inspectorTab === 'tools' ? 'active' : ''}`}
              onClick={() => setInspectorTab('tools')}
            >
              Host Tools ({(activeThread?.notes?.length || 0) + (activeThread?.checklist?.length || 0)})
            </button>
            <button
              className={`tab-btn ${inspectorTab === 'telemetry' ? 'active' : ''}`}
              onClick={() => setInspectorTab('telemetry')}
            >
              Engine Telemetry
            </button>
          </div>

          <div className="inspector-body">
            {inspectorTab === 'diff' && (
              <>
                <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center' }}>
                  <span className="mono" style={{ color: 'var(--text-secondary)' }}>
                    {gitDiff?.is_git_repo ? `branch: ${gitDiff.branch}` : 'Not a Git repo'}
                  </span>
                  <button className="btn sm" onClick={() => activeId && refreshGitDiff(activeId)}>
                    Refresh
                  </button>
                </div>
                {(!gitDiff || gitDiff.files.length === 0) && (
                  <div style={{ color: 'var(--text-muted)', fontSize: 12 }}>
                    Working tree clean — file edits made by the CLI agent will appear here live.
                  </div>
                )}
                {gitDiff?.files.map((f) => (
                  <div key={f.path} className="kv-card">
                    <div style={{ display: 'flex', justifyContent: 'space-between', marginBottom: 6 }}>
                      <strong className="mono">{f.path}</strong>
                      <span className="pill cyan">{f.status}</span>
                    </div>
                    <pre className="diff-pre">
                      {f.diff.split('\n').map((line, i) => {
                        const cls = line.startsWith('+')
                          ? 'diff-add'
                          : line.startsWith('-')
                            ? 'diff-del'
                            : line.startsWith('@@')
                              ? 'diff-hunk'
                              : '';
                        return (
                          <span key={i} className={cls}>
                            {line}
                            {'\n'}
                          </span>
                        );
                      })}
                    </pre>
                  </div>
                ))}
              </>
            )}

            {inspectorTab === 'tools' && activeThread && (
              <>
                <div className="kv-card">
                  <strong style={{ display: 'block', marginBottom: 6 }}>Checklist (Loopback MCP)</strong>
                  {!activeThread.checklist?.length && (
                    <div style={{ color: 'var(--text-muted)', fontSize: 12 }}>No checklist items yet.</div>
                  )}
                  {activeThread.checklist?.map((item) => (
                    <div key={item.id} className="kv-row">
                      <span>
                        {item.done ? '✓ ' : '○ '}
                        {item.label}
                      </span>
                    </div>
                  ))}
                </div>

                <div className="kv-card">
                  <strong style={{ display: 'block', marginBottom: 6 }}>Engineering Notes (Loopback MCP)</strong>
                  {!activeThread.notes?.length && (
                    <div style={{ color: 'var(--text-muted)', fontSize: 12 }}>No notes saved yet.</div>
                  )}
                  {activeThread.notes?.map((n) => (
                    <div key={n.id} style={{ padding: '6px 0', borderBottom: '1px solid var(--border)' }}>
                      <div style={{ fontWeight: 600 }}>{n.title}</div>
                      <div style={{ fontSize: 12, color: 'var(--text-secondary)', whiteSpace: 'pre-wrap' }}>
                        {n.content}
                      </div>
                    </div>
                  ))}
                </div>
              </>
            )}

            {inspectorTab === 'telemetry' && activeThread && (
              <>
                <div className="kv-card">
                  <strong style={{ display: 'block', marginBottom: 6 }}>Runtime Invariants & Fingerprints</strong>
                  <div className="kv-row">
                    <span>Resident PID</span>
                    <span className="mono">{activeThread.active_pid || 'none'}</span>
                  </div>
                  <div className="kv-row">
                    <span>Restart Relays</span>
                    <span className="mono">{activeThread.restart_count}</span>
                  </div>
                  <div className="kv-row">
                    <span>Compat FP</span>
                    <span className="mono">{(activeThread.compat_fingerprint || '-').slice(0, 14)}</span>
                  </div>
                  <div className="kv-row">
                    <span>Boot FP</span>
                    <span className="mono">{(activeThread.boot_fingerprint || '-').slice(0, 14)}</span>
                  </div>
                  <div className="kv-row">
                    <span>Tokens / Cost</span>
                    <span className="mono">
                      {activeThread.usage?.total_tokens || 0} tok · ${(activeThread.usage?.cost_usd || 0).toFixed(4)}
                    </span>
                  </div>
                </div>

                <div className="kv-card">
                  <strong style={{ display: 'block', marginBottom: 6 }}>Externalized Checkpoint JSON</strong>
                  <pre className="diff-pre">
                    {activeThread.checkpoint ? JSON.stringify(activeThread.checkpoint, null, 2) : 'null (no reusable checkpoint yet)'}
                  </pre>
                </div>

                <div className="kv-card">
                  <strong style={{ display: 'block', marginBottom: 6 }}>
                    Raw Canonical Event Stream ({activeThread.events?.length ?? 0})
                  </strong>
                  <div style={{ maxHeight: 260, overflowY: 'auto' }}>
                    {activeThread.events?.slice(-30).map((e) => (
                      <div key={e.id} className="kv-row mono">
                        <span>#{e.seq}</span>
                        <span style={{ color: '#a5b4fc' }}>{e.type}</span>
                      </div>
                    ))}
                  </div>
                </div>
              </>
            )}
          </div>
        </aside>
      )}

      {/* NEW THREAD MODAL */}
      {showNewThread && (
        <div className="modal-backdrop" onClick={() => setShowNewThread(false)}>
          <form className="modal-box" onClick={(e) => e.stopPropagation()} onSubmit={handleCreateThread}>
            <h3 style={{ margin: 0 }}>New Coding Agent Thread</h3>

            <div className="form-field">
              <label>Project Workspace</label>
              <select className="text-input" value={ntProject} onChange={(e) => setNtProject(e.target.value)}>
                {projects.map((p) => (
                  <option key={p.id} value={p.id}>
                    {p.name} ({p.path})
                  </option>
                ))}
              </select>
            </div>

            <div className="form-field">
              <label>Driver</label>
              <select className="text-input" value={ntDriver} onChange={(e) => setNtDriver(e.target.value)}>
                {drivers.map((d) => (
                  <option key={d.id} value={d.id}>
                    {d.display_name} [{d.protocol}] {d.has_auth ? '· Auth Ready' : '· No Explicit Auth'}
                  </option>
                ))}
              </select>
            </div>

            <div className="form-field">
              <label>Thread Title (optional)</label>
              <input
                className="text-input"
                placeholder="e.g. Refactor HTTP router"
                value={ntTitle}
                onChange={(e) => setNtTitle(e.target.value)}
              />
            </div>

            <div className="form-field">
              <label>Permission Mode</label>
              <select className="text-input" value={ntPerm} onChange={(e) => setNtPerm(e.target.value)}>
                <option value="supervised">Supervised (Ask approval)</option>
                <option value="accept_edits">Auto-Accept Edits</option>
                <option value="plan">Plan Mode</option>
                <option value="full_access">Full Access</option>
              </select>
            </div>

            <label className="checkbox-row">
              <input type="checkbox" checked={ntWorktree} onChange={(e) => setNtWorktree(e.target.checked)} />
              Isolate in new <code>git worktree</code> branch
            </label>

            <label className="checkbox-row">
              <input type="checkbox" checked={ntHostTools} onChange={(e) => setNtHostTools(e.target.checked)} />
              Inject Studio Host Tools via Loopback MCP (<code>127.0.0.1</code>)
            </label>

            <label className="checkbox-row">
              <input type="checkbox" checked={ntTrpcRunner} onChange={(e) => setNtTrpcRunner(e.target.checked)} />
              Route through <code>trpc-agent-go</code> thin adapter &amp; <code>Runner</code> (M3 verification)
            </label>

            <div style={{ display: 'flex', justifyContent: 'flex-end', gap: 8, marginTop: 6 }}>
              <button type="button" className="btn" onClick={() => setShowNewThread(false)}>
                Cancel
              </button>
              <button type="submit" className="btn primary">
                Launch Thread
              </button>
            </div>
          </form>
        </div>
      )}

      {/* INSPECT DIAGNOSTICS MODAL */}
      {showInspect && (
        <div className="modal-backdrop" onClick={() => setShowInspect(false)}>
          <div className="modal-box wide" onClick={(e) => e.stopPropagation()}>
            <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center' }}>
              <h3 style={{ margin: 0 }}>Environment &amp; Driver Diagnostics (engine.Inspect)</h3>
              <button className="btn sm" onClick={() => setShowInspect(false)}>
                Close
              </button>
            </div>
            {inspectLoading ? (
              <div style={{ padding: 20, color: 'var(--text-secondary)' }}>Probing installed CLIs...</div>
            ) : (
              inspectReports.map((r) => (
                <div key={r.driver_id} className="kv-card">
                  <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', marginBottom: 6 }}>
                    <div>
                      <strong style={{ marginRight: 8 }}>{r.driver_id}</strong>
                      <span className="pill">{r.protocol}</span>
                    </div>
                    <div style={{ display: 'flex', gap: 6 }}>
                      <span className={`pill ${r.installed ? 'green' : 'red'}`}>
                        {r.installed ? 'Installed' : 'Missing'}
                      </span>
                      <span
                        className={`pill ${
                          r.compat_status === 'supported'
                            ? 'green'
                            : r.compat_status === 'warn'
                              ? 'amber'
                              : 'red'
                        }`}
                      >
                        compat: {r.compat_status}
                      </span>
                    </div>
                  </div>
                  <div className="mono" style={{ color: 'var(--text-secondary)', marginBottom: 6 }}>
                    version: {r.version || '-'} · bin: {r.binary_path || r.error || '-'}
                  </div>
                  <div style={{ display: 'flex', gap: 5, flexWrap: 'wrap' }}>
                    {r.capabilities.session.persistent && <span className="pill cyan">persistent</span>}
                    {r.capabilities.session.resume && <span className="pill cyan">resume</span>}
                    {r.capabilities.session.fork && <span className="pill cyan">fork</span>}
                    {r.capabilities.turn.steer && <span className="pill accent">steer</span>}
                    {r.capabilities.turn.soft_cancel && <span className="pill accent">soft-cancel</span>}
                    {r.capabilities.tools.host_tools && <span className="pill green">loopback-mcp</span>}
                    {r.capabilities.approval.permission && <span className="pill amber">hitl</span>}
                  </div>
                </div>
              ))
            )}
          </div>
        </div>
      )}
    </div>
  );
}
