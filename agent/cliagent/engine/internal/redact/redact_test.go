//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package redact_test

import (
	"strings"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/internal/redact"
)

func TestRedactorScrubsLiteralsAndPatterns(t *testing.T) {
	r := redact.New("my-super-secret-value-999")
	raw := "Authorization: Bearer abcdef1234567890 sk-ant-api03-secret123456 token=my-super-secret-value-999"
	got := r.String(raw)

	for _, forbidden := range []string{"abcdef1234567890", "sk-ant-api03-secret123456", "my-super-secret-value-999"} {
		if strings.Contains(got, forbidden) {
			t.Errorf("redacted output still contains %q: %s", forbidden, got)
		}
	}
	if !strings.Contains(got, "[REDACTED]") {
		t.Errorf("expected [REDACTED] placeholder in %s", got)
	}
}
