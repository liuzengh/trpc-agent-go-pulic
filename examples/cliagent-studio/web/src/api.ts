import type { DriverEntry, ModelInfo, GitStatusSummary, InspectReport, Project, ThreadSnapshot } from './types';

async function request<T>(path: string, init?: RequestInit): Promise<T> {
  const res = await fetch(path, {
    headers: { 'Content-Type': 'application/json', ...(init?.headers || {}) },
    ...init,
  });
  const text = await res.text();
  const data = text ? JSON.parse(text) : {};
  if (!res.ok) {
    throw new Error(data.error || `HTTP ${res.status}`);
  }
  return data as T;
}

export const api = {
  bootstrap: () =>
    request<{ projects: Project[]; threads: ThreadSnapshot[]; drivers: DriverEntry[] }>('/api/bootstrap'),
  inspect: () => request<{ reports: InspectReport[] }>('/api/inspect'),
  addProject: (path: string, name?: string) =>
    request<Project>('/api/projects', { method: 'POST', body: JSON.stringify({ path, name }) }),
  createThread: (body: {
    project_id: string;
    title?: string;
    driver_id: string;
    model?: string;
    permission_mode?: string;
    system_prompt?: string;
    create_worktree?: boolean;
    enable_host_tools?: boolean;
    use_trpc_runner?: boolean;
  }) => request<ThreadSnapshot>('/api/threads', { method: 'POST', body: JSON.stringify(body) }),
  models: (id: string, refresh = false) => request<{ models: ModelInfo[]; warnings?: string[] }>(`/api/threads/${id}/models${refresh ? "?refresh=1" : ""}`),
  getThread: (id: string) => request<ThreadSnapshot>(`/api/threads/${id}`),
  sendPrompt: (id: string, prompt: string) =>
    request<ThreadSnapshot>(`/api/threads/${id}/turns`, { method: 'POST', body: JSON.stringify({ prompt }) }),
  steer: (id: string, text: string, priority: 'now' | 'next' | 'later') =>
    request<{ ok: boolean }>(`/api/threads/${id}/steer`, {
      method: 'POST',
      body: JSON.stringify({ text, priority }),
    }),
  cancel: (id: string, mode: 'soft' | 'hard') =>
    request<{ ok: boolean }>(`/api/threads/${id}/cancel`, { method: 'POST', body: JSON.stringify({ mode }) }),
  respondDecision: (id: string, requestID: string, outcome: 'allow' | 'deny', message?: string) =>
    request<{ ok: boolean }>(`/api/threads/${id}/respond`, {
      method: 'POST',
      body: JSON.stringify({ request_id: requestID, response: { outcome, message } }),
    }),
  updateSettings: (
    id: string,
    patch: { model?: string; reasoning_effort?: string; permission_mode?: string; system_prompt?: string }
  ) =>
    request<ThreadSnapshot>(`/api/threads/${id}/settings`, {
      method: 'PATCH',
      body: JSON.stringify(patch),
    }),
  killProcess: (id: string) =>
    request<ThreadSnapshot>(`/api/threads/${id}/kill-process`, { method: 'POST', body: '{}' }),
  forkThread: (id: string) =>
    request<ThreadSnapshot>(`/api/threads/${id}/fork`, { method: 'POST', body: '{}' }),
  gitDiff: (id: string) => request<GitStatusSummary>(`/api/threads/${id}/git/diff`),
};
