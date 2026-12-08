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
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
)

func TestModelSettingsValidationPersistenceAndBusy(t *testing.T) {
	ctx := context.Background()
	dir, work := t.TempDir(), t.TempDir()
	mgr, err := NewManager(ctx, Config{DataDir: dir, DefaultWorkspace: work})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close(ctx)
	// A discovered catalog is cached separately from thread settings. No native
	// CLI or credentials are needed for the HTTP validation/persistence test.
	mgr.catalogs = map[string]cachedModelCatalog{"codex\x00" + work: {catalog: modelCatalog{Models: []engine.ModelInfo{
		{ID: "model-a", ReasoningEfforts: []string{"none", "high"}},
		{ID: "model-b", ReasoningEfforts: []string{"low"}},
	}}, expires: time.Now().Add(time.Hour)}}
	tr, err := mgr.CreateThread(ctx, CreateThreadRequest{ProjectID: mgr.ListProjects()[0].ID, DriverID: "codex", Model: "model-a", ReasoningEffort: "none"})
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(mgr, nil)
	patch := func(body string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		server.ServeHTTP(w, httptest.NewRequest(http.MethodPatch, "/api/threads/"+tr.ID+"/settings", strings.NewReader(body)))
		if w.Code != want {
			t.Fatalf("%s: %d %s", body, w.Code, w.Body)
		}
	}
	patch(`{"reasoning_effort":"imaginary"}`, 400)
	patch(`{"model":"unknown"}`, 400)
	unchanged, _ := mgr.store.GetThread(tr.ID)
	if unchanged.Model != "model-a" || unchanged.ReasoningEffort != "none" {
		t.Fatal("rejected settings changed persisted selection")
	}
	patch(`{"reasoning_effort":"high"}`, 200)
	patch(`{"model":"model-b"}`, 200)
	saved, _ := mgr.store.GetThread(tr.ID)
	if saved.Model != "model-b" || saved.ReasoningEffort != "" {
		t.Fatalf("model switch retained incompatible effort: %+v", saved)
	}
	patch(`{"reasoning_effort":"low"}`, 200)
	_ = mgr.store.UpdateThread(tr.ID, func(t *ThreadRecord) { t.Status = "running" })
	patch(`{"reasoning_effort":""}`, 409)
	reopened, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	saved, _ = reopened.GetThread(tr.ID)
	if saved.ReasoningEffort != "low" {
		t.Fatal("effort not persisted")
	}
	w := httptest.NewRecorder()
	server.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/threads/"+tr.ID+"/models", nil))
	var catalog modelCatalog
	if err := json.Unmarshal(w.Body.Bytes(), &catalog); err != nil || len(catalog.Models) != 2 {
		t.Fatalf("catalog %s", w.Body)
	}
}
