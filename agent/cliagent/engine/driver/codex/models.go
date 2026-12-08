//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package codex

import (
	"context"
	"fmt"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
	proto "trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/internal/protocol/codexappserver"
)

func (c *codexConn) inspectModels(ctx context.Context) ([]engine.ModelInfo, error) {
	var models []engine.ModelInfo
	cursor := ""
	seen := map[string]bool{}
	for {
		var result struct {
			Data []struct {
				Model                     string `json:"model"`
				DisplayName               string `json:"displayName"`
				IsDefault                 bool   `json:"isDefault"`
				DefaultReasoningEffort    string `json:"defaultReasoningEffort"`
				SupportedReasoningEfforts []struct {
					ReasoningEffort string `json:"reasoningEffort"`
				} `json:"supportedReasoningEfforts"`
			} `json:"data"`
			NextCursor *string `json:"nextCursor"`
		}
		params := map[string]any{"limit": 100, "includeHidden": false}
		if cursor != "" {
			params["cursor"] = cursor
		}
		if err := c.rpc.Call(ctx, proto.MethodModelList, params, &result); err != nil {
			return nil, err
		}
		for _, m := range result.Data {
			if m.Model == "" {
				continue
			}
			info := engine.ModelInfo{ID: m.Model, DisplayName: m.DisplayName, Default: m.IsDefault, DefaultReasoningEffort: m.DefaultReasoningEffort}
			for _, effort := range m.SupportedReasoningEfforts {
				if effort.ReasoningEffort != "" {
					info.ReasoningEfforts = append(info.ReasoningEfforts, effort.ReasoningEffort)
				}
			}
			models = append(models, info)
		}
		if result.NextCursor == nil || *result.NextCursor == "" {
			return models, nil
		}
		cursor = *result.NextCursor
		if seen[cursor] {
			return nil, fmt.Errorf("model/list repeated cursor")
		}
		seen[cursor] = true
	}
}
