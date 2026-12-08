//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package cliagent

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// FromTools adapts trpc-agent-go tool.CallableTool instances into engine.HostTool
// definitions exposed to external CLIs via the local Loopback MCP gateway.
func FromTools(tools ...tool.Tool) []engine.HostTool {
	out := make([]engine.HostTool, 0, len(tools))
	for _, t := range tools {
		if t == nil {
			continue
		}
		callable, ok := t.(tool.CallableTool)
		if !ok {
			continue
		}
		decl := callable.Declaration()
		if decl == nil || decl.Name == "" {
			continue
		}
		var schemaRaw json.RawMessage
		if decl.InputSchema != nil {
			if b, err := json.Marshal(decl.InputSchema); err == nil {
				schemaRaw = b
			}
		}
		c := callable
		out = append(out, engine.HostTool{
			Name:        decl.Name,
			Description: decl.Description,
			InputSchema: schemaRaw,
			Timeout:     30 * time.Second,
			Invoke: func(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
				res, err := c.Call(ctx, []byte(args))
				if err != nil {
					return nil, err
				}
				if raw, ok := res.(json.RawMessage); ok {
					return raw, nil
				}
				if b, ok := res.([]byte); ok && json.Valid(b) {
					return json.RawMessage(b), nil
				}
				encoded, err := json.Marshal(res)
				if err != nil {
					return nil, fmt.Errorf("cliagent: marshal tool %q result: %w", decl.Name, err)
				}
				return encoded, nil
			},
		})
	}
	return out
}
