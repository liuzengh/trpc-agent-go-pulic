//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package studio

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
)

// Project represents a registered local workspace directory.
type Project struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Path      string    `json:"path"`
	IsGitRepo bool      `json:"is_git_repo"`
	Branch    string    `json:"branch,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// StudioNote is written by CLIs invoking the `studio_save_note` HostTool over Loopback MCP.
type StudioNote struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	Content   string    `json:"content"`
	CreatedAt time.Time `json:"created_at"`
}

// ChecklistItem is updated by CLIs invoking the `studio_update_checklist` HostTool.
type ChecklistItem struct {
	ID        string    `json:"id"`
	Label     string    `json:"label"`
	Done      bool      `json:"done"`
	UpdatedAt time.Time `json:"updated_at"`
}

// StoredEvent is a JSON-friendly representation of one canonical engine.Event
// (or user prompt marker) stored in the external Studio database.
type StoredEvent struct {
	ID        string          `json:"id"`
	TurnID    string          `json:"turn_id"`
	Seq       uint64          `json:"seq"`
	Timestamp time.Time       `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

// ThreadRecord is the externally persisted state of one conversation thread.
// Engine itself stays completely stateless — Checkpoint is stored right here.
type ThreadRecord struct {
	ReasoningEffort string                `json:"reasoning_effort,omitempty"`
	ID              string                `json:"id"`
	ProjectID       string                `json:"project_id"`
	Title           string                `json:"title"`
	DriverID        string                `json:"driver_id"`
	Model           string                `json:"model,omitempty"`
	PermissionMode  engine.PermissionMode `json:"permission_mode"`
	SystemPrompt    string                `json:"system_prompt,omitempty"`
	WorkDir         string                `json:"work_dir"`
	Branch          string                `json:"branch,omitempty"`
	IsWorktree      bool                  `json:"is_worktree"`
	EnableHostTools bool                  `json:"enable_host_tools"`
	UseTRPCRunner   bool                  `json:"use_trpc_runner"`
	Status          string                `json:"status"` // "idle" | "running" | "awaiting_approval" | "broken"
	Checkpoint      *engine.Checkpoint    `json:"checkpoint,omitempty"`
	Events          []StoredEvent         `json:"events"`
	Notes           []StudioNote          `json:"notes"`
	Checklist       []ChecklistItem       `json:"checklist"`
	Usage           engine.Usage          `json:"usage"`
	CreatedAt       time.Time             `json:"created_at"`
	UpdatedAt       time.Time             `json:"updated_at"`
}

type persistedState struct {
	Projects []*Project      `json:"projects"`
	Threads  []*ThreadRecord `json:"threads"`
}

// Store provides atomic JSON file persistence outside engine (Redline #3).
type Store struct {
	mu       sync.RWMutex
	filePath string
	projects map[string]*Project
	threads  map[string]*ThreadRecord
}

// OpenStore loads existing Studio state from dataDir/studio.json or starts fresh.
func OpenStore(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}
	s := &Store{
		filePath: filepath.Join(dataDir, "studio.json"),
		projects: make(map[string]*Project),
		threads:  make(map[string]*ThreadRecord),
	}
	if raw, err := os.ReadFile(s.filePath); err == nil && len(raw) > 0 {
		var ps persistedState
		if json.Unmarshal(raw, &ps) == nil {
			for _, p := range ps.Projects {
				s.projects[p.ID] = p
			}
			for _, t := range ps.Threads {
				if t.Events == nil {
					t.Events = []StoredEvent{}
				}
				if t.Notes == nil {
					t.Notes = []StudioNote{}
				}
				if t.Checklist == nil {
					t.Checklist = []ChecklistItem{}
				}
				// On fresh server startup, previously running threads return to idle
				// (resumable via persisted Checkpoint!).
				if t.Status == "running" || t.Status == "awaiting_approval" {
					t.Status = "idle"
				}
				s.threads[t.ID] = t
			}
		}
	}
	return s, nil
}

func (s *Store) saveLocked() error {
	ps := persistedState{
		Projects: make([]*Project, 0, len(s.projects)),
		Threads:  make([]*ThreadRecord, 0, len(s.threads)),
	}
	for _, p := range s.projects {
		ps.Projects = append(ps.Projects, p)
	}
	for _, t := range s.threads {
		ps.Threads = append(ps.Threads, t)
	}
	raw, err := json.MarshalIndent(ps, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.filePath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.filePath)
}

func (s *Store) SaveProject(p *Project) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.projects[p.ID] = p
	return s.saveLocked()
}

func (s *Store) ListProjects() []*Project {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*Project, 0, len(s.projects))
	for _, p := range s.projects {
		cp := *p
		out = append(out, &cp)
	}
	return out
}

func (s *Store) GetProject(id string) (*Project, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p, ok := s.projects[id]
	if !ok {
		return nil, false
	}
	cp := *p
	return &cp, true
}

func (s *Store) SaveThread(t *ThreadRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	t.UpdatedAt = time.Now().UTC()
	s.threads[t.ID] = t
	return s.saveLocked()
}

func (s *Store) UpdateThread(id string, fn func(*ThreadRecord)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.threads[id]
	if !ok {
		return os.ErrNotExist
	}
	fn(t)
	t.UpdatedAt = time.Now().UTC()
	return s.saveLocked()
}

func (s *Store) ListThreads() []*ThreadRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*ThreadRecord, 0, len(s.threads))
	for _, t := range s.threads {
		cp := cloneThreadRecord(t)
		out = append(out, cp)
	}
	return out
}

func (s *Store) GetThread(id string) (*ThreadRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	t, ok := s.threads[id]
	if !ok {
		return nil, false
	}
	return cloneThreadRecord(t), true
}

func cloneThreadRecord(t *ThreadRecord) *ThreadRecord {
	cp := *t
	// Keep empty collections as JSON arrays in HTTP and SSE snapshots.
	cp.Events = append([]StoredEvent{}, t.Events...)
	cp.Notes = append([]StudioNote{}, t.Notes...)
	cp.Checklist = append([]ChecklistItem{}, t.Checklist...)
	if t.Checkpoint != nil {
		chk := *t.Checkpoint
		cp.Checkpoint = &chk
	}
	return &cp
}
