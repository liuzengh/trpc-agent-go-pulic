//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package compat_test

import (
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/compat"
)

func TestDefaultManifestEvaluation(t *testing.T) {
	m, err := compat.DefaultManifest()
	if err != nil {
		t.Fatalf("load default manifest: %v", err)
	}

	cases := []struct {
		driver  string
		version string
		want    compat.Status
	}{
		{"claude", "2.1.332 (Claude Code)", compat.StatusSupported},
		{"claude", "2.0.5", compat.StatusWarn},
		{"claude", "1.9.9", compat.StatusBlocked},
		{"codex", "codex-cli 0.169.1", compat.StatusSupported},
		{"codex", "codex-cli 0.120.0", compat.StatusWarn},
		{"codex", "codex-cli 0.50.0", compat.StatusBlocked},
		{"acp", "2.186.0", compat.StatusSupported},
	}

	for _, tc := range cases {
		got, _ := m.Evaluate(tc.driver, tc.version)
		if got != tc.want {
			t.Errorf("Evaluate(%q, %q) = %q, want %q", tc.driver, tc.version, got, tc.want)
		}
	}
}
