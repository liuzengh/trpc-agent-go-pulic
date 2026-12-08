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
	"bufio"
	"os"
	"path/filepath"
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
)

// ProviderAuthMap holds explicit credentials loaded from env files or process
// environment variables. Secrets are NEVER serialized to API responses.
type ProviderAuthMap struct {
	ClaudeAuth  engine.AuthSpec
	ClaudeModel string
	CodexAuth   engine.AuthSpec
	CodexModel  string
	CursorAuth  engine.AuthSpec
}

// LoadProviderAuth reads explicit credentials from envDir (if present) and
// overlays any explicitly exported environment variables.
func LoadProviderAuth(envDir string) ProviderAuthMap {
	var out ProviderAuthMap

	if envDir != "" {
		claudeVars := parseShellExports(filepath.Join(envDir, "agent", "claude-code.sh"))
		if tok := claudeVars["ANTHROPIC_AUTH_TOKEN"]; tok != "" {
			out.ClaudeAuth.Mode = engine.AuthModeBearer
			out.ClaudeAuth.Token = tok
		}
		if key := claudeVars["ANTHROPIC_API_KEY"]; key != "" && out.ClaudeAuth.Token == "" {
			out.ClaudeAuth.Mode = engine.AuthModeAPIKey
			out.ClaudeAuth.APIKey = key
		}
		if u := claudeVars["ANTHROPIC_BASE_URL"]; u != "" {
			out.ClaudeAuth.BaseURL = u
		}
		if m := claudeVars["ANTHROPIC_MODEL"]; m != "" {
			out.ClaudeModel = m
		}

		gptVars := parseShellExports(filepath.Join(envDir, "llm", "gpt.sh"))
		if key := gptVars["OPENAI_API_KEY"]; key != "" {
			out.CodexAuth.Mode = engine.AuthModeAPIKey
			out.CodexAuth.APIKey = key
		}
		if u := firstNonEmptyStr(gptVars["OPENAI_BASE_URL"], gptVars["BASE_URL"]); u != "" {
			out.CodexAuth.BaseURL = u
		}
		if m := gptVars["MODEL_NAME"]; m != "" {
			out.CodexModel = m
		}

		cursorVars := parseShellExports(filepath.Join(envDir, "agent", "cursor.sh"))
		if key := cursorVars["CURSOR_API_KEY"]; key != "" {
			out.CursorAuth.Mode = engine.AuthModeAPIKey
			out.CursorAuth.APIKey = key
		}
	}

	// Process env overrides file defaults when explicitly set.
	if v := os.Getenv("ANTHROPIC_AUTH_TOKEN"); v != "" {
		out.ClaudeAuth.Mode = engine.AuthModeBearer
		out.ClaudeAuth.Token = v
	}
	if v := os.Getenv("ANTHROPIC_API_KEY"); v != "" && out.ClaudeAuth.Token == "" {
		out.ClaudeAuth.Mode = engine.AuthModeAPIKey
		out.ClaudeAuth.APIKey = v
	}
	if v := os.Getenv("ANTHROPIC_BASE_URL"); v != "" {
		out.ClaudeAuth.BaseURL = v
	}
	if v := os.Getenv("ANTHROPIC_MODEL"); v != "" {
		out.ClaudeModel = v
	}
	if v := os.Getenv("OPENAI_API_KEY"); v != "" {
		out.CodexAuth.Mode = engine.AuthModeAPIKey
		out.CodexAuth.APIKey = v
	}
	if v := firstNonEmptyStr(os.Getenv("OPENAI_BASE_URL"), os.Getenv("BASE_URL")); v != "" {
		out.CodexAuth.BaseURL = v
	}
	if v := os.Getenv("MODEL_NAME"); v != "" {
		out.CodexModel = v
	}
	if v := os.Getenv("CURSOR_API_KEY"); v != "" {
		out.CursorAuth.Mode = engine.AuthModeAPIKey
		out.CursorAuth.APIKey = v
	}

	return out
}

func parseShellExports(path string) map[string]string {
	out := make(map[string]string)
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		v = strings.Trim(v, `"'`)
		if k != "" && v != "" {
			out[k] = v
		}
	}
	return out
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
