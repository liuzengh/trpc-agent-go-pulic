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
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
)

// Server exposes CLI Agent Studio's REST + SSE API and optional static SPA files.
type Server struct {
	mgr    *Manager
	mux    *http.ServeMux
	static fs.FS
}

// NewServer constructs an HTTP handler for CLI Agent Studio.
func NewServer(mgr *Manager, staticFS fs.FS) *Server {
	s := &Server{
		mgr:    mgr,
		mux:    http.NewServeMux(),
		static: staticFS,
	}
	s.routes()
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Allow local Vite dev server during frontend development.
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PATCH, DELETE, OPTIONS")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) routes() {
	s.mux.HandleFunc("/api/bootstrap", s.handleBootstrap)
	s.mux.HandleFunc("/api/inspect", s.handleInspect)
	s.mux.HandleFunc("/api/projects", s.handleProjects)
	s.mux.HandleFunc("/api/threads", s.handleThreads)
	s.mux.HandleFunc("/api/threads/", s.handleThreadSubroutes)
	s.mux.HandleFunc("/", s.handleStatic)
}

func (s *Server) handleBootstrap(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"projects": s.mgr.ListProjects(),
		"threads":  s.mgr.ListThreads(),
		"drivers":  s.mgr.ListDrivers(),
	})
}

func (s *Server) handleInspect(w http.ResponseWriter, r *http.Request) {
	reports := s.mgr.InspectAll(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{"reports": reports})
}

func (s *Server) handleProjects(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"projects": s.mgr.ListProjects()})
	case http.MethodPost:
		var req struct {
			Path string `json:"path"`
			Name string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		p, err := s.mgr.AddProject(r.Context(), req.Path, req.Name)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusCreated, p)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleThreads(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"threads": s.mgr.ListThreads()})
	case http.MethodPost:
		var req CreateThreadRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		snap, err := s.mgr.CreateThread(r.Context(), req)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusCreated, snap)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleThreadSubroutes(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/threads/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		http.NotFound(w, r)
		return
	}
	threadID := parts[0]
	action := ""
	if len(parts) > 1 {
		action = strings.Join(parts[1:], "/")
	}

	switch action {
	case "":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		snap, err := s.mgr.GetThreadSnapshot(threadID)
		if err != nil {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		writeJSON(w, http.StatusOK, snap)

	case "events":
		s.handleSSE(w, r, threadID)

	case "turns":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Prompt string `json:"prompt"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		snap, err := s.mgr.SendPrompt(r.Context(), threadID, req.Prompt)
		if err != nil {
			writeErr(w, statusForError(err), err)
			return
		}
		writeJSON(w, http.StatusAccepted, snap)

	case "steer":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Text     string               `json:"text"`
			Priority engine.SteerPriority `json:"priority"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if err := s.mgr.Steer(r.Context(), threadID, req.Text, req.Priority); err != nil {
			writeErr(w, statusForError(err), err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})

	case "cancel":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Mode engine.CancelMode `json:"mode"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if err := s.mgr.Cancel(r.Context(), threadID, req.Mode); err != nil {
			writeErr(w, statusForError(err), err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})

	case "respond":
		var req struct {
			RequestID string                  `json:"request_id"`
			Response  engine.DecisionResponse `json:"response"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if err := s.mgr.RespondDecision(r.Context(), threadID, req.RequestID, req.Response); err != nil {
			writeErr(w, statusForError(err), err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})

	case "models":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		catalog, err := s.mgr.threadModels(r.Context(), threadID, r.URL.Query().Get("refresh") == "1")
		if err != nil {
			writeErr(w, statusForError(err), err)
			return
		}
		writeJSON(w, http.StatusOK, catalog)
	case "settings":
		if r.Method != http.MethodPatch && r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Model           *string                `json:"model"`
			ReasoningEffort *string                `json:"reasoning_effort"`
			PermissionMode  *engine.PermissionMode `json:"permission_mode"`
			SystemPrompt    *string                `json:"system_prompt"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		snap, err := s.mgr.updateSettings(r.Context(), threadID, req.Model, req.ReasoningEffort, req.PermissionMode, req.SystemPrompt)
		if err != nil {
			writeErr(w, statusForError(err), err)
			return
		}
		writeJSON(w, http.StatusOK, snap)

	case "kill-process":
		snap, err := s.mgr.KillProcess(r.Context(), threadID)
		if err != nil {
			writeErr(w, statusForError(err), err)
			return
		}
		writeJSON(w, http.StatusOK, snap)

	case "fork":
		snap, err := s.mgr.ForkThread(r.Context(), threadID)
		if err != nil {
			writeErr(w, statusForError(err), err)
			return
		}
		writeJSON(w, http.StatusCreated, snap)

	case "git/diff":
		snap, err := s.mgr.GetThreadSnapshot(threadID)
		if err != nil {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		writeJSON(w, http.StatusOK, InspectGitDiff(r.Context(), snap.WorkDir))

	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleSSE(w http.ResponseWriter, r *http.Request, threadID string) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	snap, err := s.mgr.GetThreadSnapshot(threadID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	ch, unsub := s.mgr.Subscribe(threadID)
	defer unsub()

	// Push initial snapshot immediately upon connect.
	sendSSE(w, flusher, SSEMessage{Kind: "thread_updated", Thread: snap})

	for {
		select {
		case <-r.Context().Done():
			return
		case msg := <-ch:
			sendSSE(w, flusher, msg)
		}
	}
}

func sendSSE(w http.ResponseWriter, flusher http.Flusher, msg SSEMessage) {
	b, err := json.Marshal(msg)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
	flusher.Flush()
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if s.static == nil {
		http.Error(w, "frontend bundle not built yet", http.StatusNotFound)
		return
	}
	cleanPath := strings.TrimPrefix(r.URL.Path, "/")
	if cleanPath != "" && cleanPath != "index.html" {
		if info, err := fs.Stat(s.static, cleanPath); err == nil && !info.IsDir() {
			http.FileServer(http.FS(s.static)).ServeHTTP(w, r)
			return
		}
	}
	indexBytes, err := fs.ReadFile(s.static, "index.html")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(indexBytes)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func statusForError(err error) int {
	var capErr *engine.CapabilityError
	switch {
	case errors.As(err, &capErr):
		return http.StatusUnprocessableEntity
	case errors.Is(err, os.ErrNotExist):
		return http.StatusNotFound
	case errors.Is(err, engine.ErrSessionBusy), errors.Is(err, engine.ErrTurnNotActive):
		return http.StatusConflict
	default:
		return http.StatusBadRequest
	}
}
