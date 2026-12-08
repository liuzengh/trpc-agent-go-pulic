//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package profile_test

import (
	"strings"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/profile"
)

func TestBuildWhitelistedEnvBlocksHostSecrets(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-host-leak-anthropic")
	t.Setenv("OPENAI_API_KEY", "sk-host-leak-openai")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws-secret-leak")
	t.Setenv("CUSTOM_UNDECLARED_SECRET", "undeclared-leak")

	env := profile.BuildWhitelistedEnv(profile.EnvOptions{
		ProfileEnvKey: "TEST_PROFILE_DIR",
		ProfileDir:    "/tmp/isolated",
		ExplicitEnv: map[string]string{
			"ANTHROPIC_AUTH_TOKEN": "explicit-bearer-token",
		},
		OverlayEnv: map[string]string{
			"MY_APP_FLAG": "1",
		},
	})

	envMap := make(map[string]string, len(env))
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		envMap[k] = v
	}

	for _, blocked := range []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "AWS_SECRET_ACCESS_KEY", "CUSTOM_UNDECLARED_SECRET"} {
		if _, exists := envMap[blocked]; exists {
			t.Errorf("host secret %q leaked into whitelisted child env", blocked)
		}
	}
	if envMap["TEST_PROFILE_DIR"] != "/tmp/isolated" {
		t.Errorf("missing profile dir env var")
	}
	if envMap["ANTHROPIC_AUTH_TOKEN"] != "explicit-bearer-token" {
		t.Errorf("missing explicit credential")
	}
	if envMap["MY_APP_FLAG"] != "1" {
		t.Errorf("missing overlay env var")
	}
}
