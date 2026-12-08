//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package acp

import (
	"context"
	"fmt"
	acpsdk "github.com/coder/acp-go-sdk"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
)

func modelOption(options []acpsdk.SessionConfigOption) *acpsdk.SessionConfigOptionSelect {
	for _, option := range options {
		if s := option.Select; s != nil && s.Category != nil && string(*s.Category) == "model" {
			return s
		}
	}
	return nil
}

func modelChoices(option *acpsdk.SessionConfigOptionSelect) []engine.ModelInfo {
	if option == nil {
		return nil
	}
	var choices []acpsdk.SessionConfigSelectOption
	if option.Options.Ungrouped != nil {
		choices = append(choices, (*option.Options.Ungrouped)...)
	}
	if option.Options.Grouped != nil {
		for _, g := range *option.Options.Grouped {
			choices = append(choices, g.Options...)
		}
	}
	var models []engine.ModelInfo
	for _, c := range choices {
		models = append(models, engine.ModelInfo{ID: string(c.Value), DisplayName: c.Name, Default: c.Value == option.CurrentValue})
	}
	return models
}

func (c *acpConn) inspectModels(ctx context.Context) ([]engine.ModelInfo, error) {
	response, err := c.sdkConn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: c.workDir, McpServers: []acpsdk.McpServer{}})
	if err != nil {
		return nil, err
	}
	return modelChoices(modelOption(response.ConfigOptions)), nil
}

func (c *acpConn) selectModel(ctx context.Context, sessionID acpsdk.SessionId, options []acpsdk.SessionConfigOption, model string) error {
	if model == "" {
		return nil
	}
	option := modelOption(options)
	if option == nil {
		return fmt.Errorf("%w: ACP agent did not advertise a model selector", engine.ErrInvalidSpec)
	}
	found := false
	for _, m := range modelChoices(option) {
		if m.ID == model {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("%w: model %q was not advertised by the ACP agent", engine.ErrInvalidSpec, model)
	}
	if string(option.CurrentValue) == model {
		return nil
	}
	_, err := c.sdkConn.SetSessionConfigOption(ctx, acpsdk.SetSessionConfigOptionRequest{ValueId: &acpsdk.SetSessionConfigOptionValueId{SessionId: sessionID, ConfigId: option.Id, Value: acpsdk.SessionConfigValueId(model)}})
	return err
}
