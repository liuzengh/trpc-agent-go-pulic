//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package compat

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
)

//go:embed manifest.json
var embeddedManifestJSON []byte

// Status indicates a CLI version's compatibility tier.
type Status string

const (
	StatusSupported Status = "supported"
	StatusWarn      Status = "warn"
	StatusBlocked   Status = "blocked"
	StatusUnknown   Status = "unknown"
)

// Rule maps a space-separated SemVer constraint range (e.g. ">=2.0.0 <2.1.0")
// to a compatibility status and human-readable diagnostic note.
type Rule struct {
	Range  string `json:"range"`
	Status Status `json:"status"`
	Note   string `json:"note,omitempty"`
}

// DriverEntry captures the version compatibility matrix for one driver ID.
type DriverEntry struct {
	MinSupported   string `json:"min_supported"`
	VerifiedPinned string `json:"verified_pinned"`
	Rules          []Rule `json:"rules"`
}

// Manifest is the live compatibility table embedded in the engine binary and
// optionally overridden at runtime from an external JSON file.
type Manifest struct {
	SchemaVersion int                    `json:"schema_version"`
	UpdatedAt     string                 `json:"updated_at"`
	Drivers       map[string]DriverEntry `json:"drivers"`
}

// DefaultManifest returns a freshly decoded copy of the embedded manifest.json.
func DefaultManifest() (*Manifest, error) {
	return ParseManifest(embeddedManifestJSON)
}

// LoadManifestFile loads a compatibility manifest override from path.
func LoadManifestFile(path string) (*Manifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("compat: read manifest %q: %w", path, err)
	}
	return ParseManifest(data)
}

// ParseManifest decodes a JSON manifest payload.
func ParseManifest(data []byte) (*Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("compat: parse manifest: %w", err)
	}
	if m.Drivers == nil {
		m.Drivers = make(map[string]DriverEntry)
	}
	return &m, nil
}

// Evaluate checks rawVersion for driverID against the manifest rules.
func (m *Manifest) Evaluate(driverID, rawVersion string) (Status, string) {
	if m == nil {
		return StatusUnknown, "no compatibility manifest loaded"
	}
	entry, ok := m.Drivers[driverID]
	if !ok {
		return StatusUnknown, fmt.Sprintf("driver %q not listed in compat manifest", driverID)
	}
	ver, ok := ExtractSemVer(rawVersion)
	if !ok {
		return StatusUnknown, fmt.Sprintf("could not parse semver from %q", rawVersion)
	}
	for _, rule := range entry.Rules {
		if matchRange(ver, rule.Range) {
			return rule.Status, rule.Note
		}
	}
	if entry.MinSupported != "" {
		if minV, ok := ExtractSemVer(entry.MinSupported); ok && compareSemVer(ver, minV) < 0 {
			return StatusBlocked, fmt.Sprintf("version %s is below min_supported %s", ver, entry.MinSupported)
		}
	}
	return StatusSupported, ""
}

// SemVer represents a parsed major.minor.patch version triple.
type SemVer struct {
	Major int
	Minor int
	Patch int
}

func (v SemVer) String() string {
	return fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
}

var semverRe = regexp.MustCompile(`(\d+)\.(\d+)\.(\d+)`)

// ExtractSemVer extracts the first major.minor.patch triple from arbitrary CLI
// `--version` output (e.g. "codex-cli 0.169.1", "2.1.332 (Claude Code)").
func ExtractSemVer(raw string) (SemVer, bool) {
	matches := semverRe.FindStringSubmatch(raw)
	if len(matches) != 4 {
		return SemVer{}, false
	}
	maj, err1 := strconv.Atoi(matches[1])
	min, err2 := strconv.Atoi(matches[2])
	pat, err3 := strconv.Atoi(matches[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return SemVer{}, false
	}
	return SemVer{Major: maj, Minor: min, Patch: pat}, true
}

func compareSemVer(a, b SemVer) int {
	if a.Major != b.Major {
		if a.Major < b.Major {
			return -1
		}
		return 1
	}
	if a.Minor != b.Minor {
		if a.Minor < b.Minor {
			return -1
		}
		return 1
	}
	if a.Patch != b.Patch {
		if a.Patch < b.Patch {
			return -1
		}
		return 1
	}
	return 0
}

func matchRange(v SemVer, expr string) bool {
	tokens := strings.Fields(strings.TrimSpace(expr))
	if len(tokens) == 0 {
		return false
	}
	for _, tok := range tokens {
		if !matchConstraint(v, tok) {
			return false
		}
	}
	return true
}

func matchConstraint(v SemVer, c string) bool {
	ops := []string{">=", "<=", ">", "<", "=", "^"}
	op := "="
	verStr := c
	for _, candidate := range ops {
		if strings.HasPrefix(c, candidate) {
			op = candidate
			verStr = strings.TrimPrefix(c, candidate)
			break
		}
	}
	target, ok := ExtractSemVer(verStr)
	if !ok {
		return false
	}
	cmp := compareSemVer(v, target)
	switch op {
	case ">=":
		return cmp >= 0
	case "<=":
		return cmp <= 0
	case ">":
		return cmp > 0
	case "<":
		return cmp < 0
	case "=":
		return cmp == 0
	case "^":
		if cmp < 0 {
			return false
		}
		if target.Major > 0 {
			return v.Major == target.Major
		}
		if target.Minor > 0 {
			return v.Major == 0 && v.Minor == target.Minor
		}
		return v == target
	default:
		return false
	}
}
