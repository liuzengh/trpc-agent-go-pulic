//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package redact

import (
	"regexp"
	"sort"
	"strings"
)

const mask = "[REDACTED]"

var defaultPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)(authorization\s*[:=]\s*bearer\s+)([^\s"'\x60,;]+)`),
	regexp.MustCompile(`(?i)(bearer\s+)([A-Za-z0-9._\-=/+]{12,})`),
	regexp.MustCompile(`(?i)((?:x-api-key|api[_-]?key|auth[_-]?token|access[_-]?token|secret[_-]?key)\s*[:=]\s*["']?)([^\s"',;]+)`),
	regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{12,}\b`),
	regexp.MustCompile(`\bkey_[A-Za-z0-9_-]{12,}\b`),
}

// Redactor scrubs both known secret token patterns and caller-supplied literal
// secret values from logs, stderr captures, and failure details.
type Redactor struct {
	literals []string
}

// New constructs a Redactor that scrubs default credential patterns plus any
// explicit secret literals (ignoring very short strings < 4 bytes).
func New(secrets ...string) *Redactor {
	seen := make(map[string]struct{}, len(secrets))
	var literals []string
	for _, s := range secrets {
		s = strings.TrimSpace(s)
		if len(s) < 4 {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		literals = append(literals, s)
	}
	// Replace longest literals first so substrings cannot partially mask a longer token.
	sort.Slice(literals, func(i, j int) bool {
		return len(literals[i]) > len(literals[j])
	})
	return &Redactor{literals: literals}
}

// String redacts sensitive values from input.
func (r *Redactor) String(input string) string {
	if input == "" {
		return ""
	}
	out := input
	if r != nil {
		for _, lit := range r.literals {
			if strings.Contains(out, lit) {
				out = strings.ReplaceAll(out, lit, mask)
			}
		}
	}
	for _, re := range defaultPatterns {
		if re.NumSubexp() >= 2 {
			out = re.ReplaceAllString(out, "${1}"+mask)
		} else {
			out = re.ReplaceAllString(out, mask)
		}
	}
	return out
}

// String redacts input using default credential patterns.
func String(input string) string {
	return (*Redactor)(nil).String(input)
}
