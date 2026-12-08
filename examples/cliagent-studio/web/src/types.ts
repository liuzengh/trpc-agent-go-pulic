export interface Capabilities {
  session: { persistent: boolean; resume: boolean; fork: boolean; multiplex: boolean };
  turn: { steer: boolean; priority_now: boolean; soft_cancel: boolean; per_turn_model: boolean; output_schema: boolean };
  approval: { permission: boolean; plan_review: boolean; question: boolean; live_only: boolean; enforcement?: string };
  context: { reasoning_effort?: boolean; system_prompt: boolean; hot_switch_model: boolean; hot_switch_perm_mode: boolean; compact: boolean };
  tools: { host_tools: boolean; skills: boolean };
  planning: { todo: boolean; subagents: boolean; background: boolean };
  inspect: { models: boolean; quota: boolean };
}

export interface Project {
  id: string;
  name: string;
  path: string;
  is_git_repo: boolean;
  branch?: string;
  created_at: string;
}

export interface DriverEntry {
  id: string;
  display_name: string;
  protocol: string;
  default_model?: string;
  has_auth: boolean;
  capabilities: Capabilities;
}

export interface ModelInfo {
  id: string;
  display_name?: string;
  default?: boolean;
  reasoning_efforts?: string[];
  default_reasoning_effort?: string;
}

export interface InspectReport {
  driver_id: string;
  protocol: string;
  binary_path?: string;
  installed: boolean;
  version?: string;
  compat_status: 'supported' | 'warn' | 'blocked' | 'unknown';
  compat_note?: string;
  capabilities: Capabilities;
  sandbox: { mode: string; supported: boolean; reason?: string };
  auth_ready?: boolean;
  models?: ModelInfo[];
  warnings?: string[];
  error?: string;
}

export interface Checkpoint {
  version: number;
  driver_id: string;
  provider_session_id: string;
  compat_fingerprint: string;
  work_dir: string;
  created_at: string;
}

export interface StudioNote {
  id: string;
  title: string;
  content: string;
  created_at: string;
}

export interface ChecklistItem {
  id: string;
  label: string;
  done: boolean;
  updated_at: string;
}

export interface Usage {
  input_tokens?: number;
  output_tokens?: number;
  cached_tokens?: number;
  reasoning_tokens?: number;
  total_tokens?: number;
  cost_usd?: number;
}

export interface StoredEvent {
  id: string;
  turn_id: string;
  seq: number;
  timestamp: string;
  type: string;
  payload: any;
}

export interface ThreadSnapshot {
  id: string;
  project_id: string;
  title: string;
  driver_id: string;
  model?: string;
  reasoning_effort?: string;
  permission_mode: 'default' | 'supervised' | 'accept_edits' | 'plan' | 'full_access';
  system_prompt?: string;
  work_dir: string;
  branch?: string;
  is_worktree: boolean;
  enable_host_tools: boolean;
  use_trpc_runner: boolean;
  status: 'idle' | 'running' | 'awaiting_approval' | 'broken';
  checkpoint?: Checkpoint;
  events: StoredEvent[] | null;
  notes: StudioNote[] | null;
  checklist: ChecklistItem[] | null;
  usage: Usage;
  created_at: string;
  updated_at: string;
  active_pid: number;
  active_turn_id?: string;
  compat_fingerprint?: string;
  boot_fingerprint?: string;
  capabilities: Capabilities;
  restart_count: number;
}

export interface GitFileDiff {
  path: string;
  status: string;
  diff: string;
}

export interface GitStatusSummary {
  is_git_repo: boolean;
  branch?: string;
  work_dir: string;
  files: GitFileDiff[];
  raw_diff?: string;
}
