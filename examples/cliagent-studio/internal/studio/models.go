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
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
)

type modelCatalog struct {
	Models   []engine.ModelInfo `json:"models"`
	Warnings []string           `json:"warnings,omitempty"`
}

type cachedModelCatalog struct {
	catalog modelCatalog
	expires time.Time
}

func (m *Manager) driverModels(ctx context.Context, driverID, workDir string, refresh bool) (modelCatalog, error) {
	entry, ok := m.drivers[driverID]
	if !ok {
		return modelCatalog{}, fmt.Errorf("unknown driver %q", driverID)
	}
	key := driverID + "\x00" + workDir
	m.catalogMu.Lock()
	defer m.catalogMu.Unlock()
	if c, ok := m.catalogs[key]; ok && !refresh && time.Now().Before(c.expires) {
		return c.catalog, nil
	}
	catalog := modelCatalog{Models: []engine.ModelInfo{}}
	if driverID != DemoDriverID {
		report, err := m.eng.Inspect(ctx, entry.driver, engine.InspectRequest{WorkDir: workDir, Auth: entry.auth, ProbeAuth: true})
		if err != nil {
			return catalog, err
		}
		catalog.Models = append(catalog.Models, report.Models...)
		for _, warning := range report.Warnings {
			catalog.Warnings = append(catalog.Warnings, modelWarning(warning))
		}
		if report.Error != "" {
			catalog.Warnings = append(catalog.Warnings, report.Error)
		}
	}
	if entry.DefaultModel != "" {
		index := slices.IndexFunc(catalog.Models, func(model engine.ModelInfo) bool { return model.ID == entry.DefaultModel })
		if index < 0 {
			catalog.Models = append(catalog.Models, engine.ModelInfo{ID: entry.DefaultModel, DisplayName: entry.DefaultModel + " (configured)"})
			index = len(catalog.Models) - 1
		}
		// Explicit startup configuration can opt into a provider value not yet in
		// the native catalog, such as a gateway-supported "none" effort.
		if effort := entry.DefaultReasoningEffort; effort != "" && !slices.Contains(catalog.Models[index].ReasoningEfforts, effort) {
			catalog.Models[index].ReasoningEfforts = append(append([]string(nil), catalog.Models[index].ReasoningEfforts...), effort)
		}
	}
	if m.catalogs == nil {
		m.catalogs = map[string]cachedModelCatalog{}
	}
	ttl := 5 * time.Minute
	if len(catalog.Warnings) > 0 {
		ttl = 15 * time.Second
	}
	m.catalogs[key] = cachedModelCatalog{catalog: catalog, expires: time.Now().Add(ttl)}
	return catalog, nil
}

func (m *Manager) threadModels(ctx context.Context, threadID string, refresh bool) (modelCatalog, error) {
	tr, ok := m.store.GetThread(threadID)
	if !ok {
		return modelCatalog{}, os.ErrNotExist
	}
	catalog, err := m.driverModels(ctx, tr.DriverID, tr.WorkDir, refresh)
	if err != nil {
		return catalog, err
	}
	catalog.Models = append([]engine.ModelInfo{}, catalog.Models...)
	// Preserve older/custom selections for display without inventing supported levels.
	if tr.Model != "" && !slices.ContainsFunc(catalog.Models, func(model engine.ModelInfo) bool { return model.ID == tr.Model }) {
		catalog.Models = append(catalog.Models, engine.ModelInfo{ID: tr.Model, DisplayName: tr.Model + " (current)"})
	}
	return catalog, nil
}

func (m *Manager) validateModelSettings(ctx context.Context, tr *ThreadRecord) error {
	catalog, err := m.driverModels(ctx, tr.DriverID, tr.WorkDir, false)
	if err != nil {
		return err
	}
	if tr.Model == "" && tr.ReasoningEffort == "" {
		return nil
	}
	for _, model := range catalog.Models {
		if model.ID != tr.Model {
			continue
		}
		if tr.ReasoningEffort == "" || slices.Contains(model.ReasoningEfforts, tr.ReasoningEffort) {
			return nil
		}
		return fmt.Errorf("%w: Think Level %q is not advertised for model %q", engine.ErrInvalidSpec, tr.ReasoningEffort, tr.Model)
	}
	if old, ok := m.store.GetThread(tr.ID); ok && old.Model == tr.Model && old.ReasoningEffort == tr.ReasoningEffort {
		return nil
	}
	return fmt.Errorf("%w: model %q is not advertised by this CLI", engine.ErrInvalidSpec, tr.Model)
}

func modelWarning(warning string) string {
	text := strings.TrimPrefix(warning, "model probe: ")
	var detail struct {
		Message string `json:"message"`
	}
	if json.Unmarshal([]byte(text), &detail) == nil && detail.Message != "" {
		return "Models unavailable: " + detail.Message
	}
	return warning
}
