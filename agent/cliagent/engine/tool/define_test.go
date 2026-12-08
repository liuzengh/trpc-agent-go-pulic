//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package tool_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/tool"
)

func TestDefineGenericToolAndReject(t *testing.T) {
	type AddIn struct {
		A int `json:"a" description:"first operand"`
		B int `json:"b,omitempty"`
	}
	type AddOut struct {
		Sum int `json:"sum"`
	}

	ht := tool.Define("sum_tool", "adds numbers", func(_ context.Context, in AddIn) (AddOut, error) {
		if in.A < 0 {
			return AddOut{}, tool.Reject("a must be non-negative")
		}
		return AddOut{Sum: in.A + in.B}, nil
	})

	if !strings.Contains(string(ht.InputSchema), `"first operand"`) {
		t.Fatalf("expected derived schema with description, got %s", string(ht.InputSchema))
	}

	rawOut, err := ht.Invoke(context.Background(), json.RawMessage(`{"a":10,"b":5}`))
	if err != nil {
		t.Fatalf("invoke failed: %v", err)
	}
	var out AddOut
	if err := json.Unmarshal(rawOut, &out); err != nil || out.Sum != 15 {
		t.Fatalf("unexpected output %s (err=%v)", string(rawOut), err)
	}

	_, err = ht.Invoke(context.Background(), json.RawMessage(`{"a":-1}`))
	if !tool.IsRejection(err) {
		t.Fatalf("expected RejectionError, got %v", err)
	}
}
