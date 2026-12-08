//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package profile

import (
	"os"
	"sort"
	"strings"
)

// defaultAllowedHostEnvKeys is the strict whitelist of non-secret OS runtime
// environment variables permitted to pass through from the host environment.
// Host credentials (*_API_KEY, *_TOKEN, *_SECRET, AWS_*, ANTHROPIC_*, OPENAI_*,
// CURSOR_*, etc.) are NEVER implicitly inherited.
var defaultAllowedHostEnvKeys = map[string]bool{
	"PATH":                true,
	"HOME":                true,
	"USER":                true,
	"LOGNAME":             true,
	"SHELL":               true,
	"TERM":                true,
	"COLORTERM":           true,
	"LANG":                true,
	"LANGUAGE":            true,
	"TZ":                  true,
	"TMPDIR":              true,
	"TMP":                 true,
	"TEMP":                true,
	"XDG_RUNTIME_DIR":     true,
	"HTTP_PROXY":          true,
	"HTTPS_PROXY":         true,
	"NO_PROXY":            true,
	"http_proxy":          true,
	"https_proxy":         true,
	"no_proxy":            true,
	"SSL_CERT_FILE":       true,
	"SSL_CERT_DIR":        true,
	"NODE_EXTRA_CA_CERTS": true,
	"GOPATH":              true,
	"GOMODCACHE":          true,
	"GOCACHE":             true,
	"GOROOT":              true,
	"GOTOOLCHAIN":         true,
}

var allowedHostPrefixes = []string{
	"LC_",
}

// EnvOptions configures whitelisted child-process environment construction.
type EnvOptions struct {
	// ProfileEnvKey is the isolated profile directory env var (e.g. CLAUDE_CONFIG_DIR).
	ProfileEnvKey string
	// ProfileDir is the Dedicated Profile root directory.
	ProfileDir string
	// ExplicitEnv contains driver-projected explicit credentials and settings.
	ExplicitEnv map[string]string
	// OverlayEnv contains caller-specified L3 overlay environment variables.
	OverlayEnv map[string]string
	// ExtraAllowedHostKeys optionally allows specific additional non-secret
	// host keys (e.g. for test-binary re-exec flags in conformance tests).
	ExtraAllowedHostKeys []string
}

// BuildWhitelistedEnv constructs a deterministic, sorted child environment from
// the strict OS runtime whitelist plus explicit credentials and overlay vars.
// This is the ONLY function in engine allowed to read os.Environ() (enforced by
// TestL0NoUncontrolledOSEnviron).
func BuildWhitelistedEnv(opts EnvOptions) []string {
	extraAllowed := make(map[string]bool, len(opts.ExtraAllowedHostKeys))
	for _, k := range opts.ExtraAllowedHostKeys {
		extraAllowed[k] = true
	}

	merged := make(map[string]string)
	for _, kv := range os.Environ() {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		if isHostKeyAllowed(k, extraAllowed) {
			merged[k] = v
		}
	}

	// Overlay vars override base OS vars; explicit driver/auth vars override overlay.
	for k, v := range opts.OverlayEnv {
		if k == "" {
			continue
		}
		merged[k] = v
	}
	for k, v := range opts.ExplicitEnv {
		if k == "" {
			continue
		}
		merged[k] = v
	}
	if opts.ProfileEnvKey != "" && opts.ProfileDir != "" {
		merged[opts.ProfileEnvKey] = opts.ProfileDir
	}

	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+merged[k])
	}
	return out
}

func isHostKeyAllowed(key string, extra map[string]bool) bool {
	if extra[key] {
		return true
	}
	if defaultAllowedHostEnvKeys[key] {
		return true
	}
	for _, prefix := range allowedHostPrefixes {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}
