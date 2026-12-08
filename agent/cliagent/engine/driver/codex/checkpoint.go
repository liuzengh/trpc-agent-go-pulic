//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package codex

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
)

// Native Codex rollout transcripts must outlive the disposable CODEX_HOME
// profile. Capture only this thread's rollout JSONL files in the caller-owned
// Checkpoint.Data — never SQLite databases, auth.json, config.toml, or other threads.
const maxSessionArchiveSize = 64 << 20

type sessionArchive struct {
	Version int    `json:"codex_session_version"`
	Archive []byte `json:"archive_gzip"`
}

func validThreadID(id string) bool {
	return id != "" && strings.IndexFunc(id, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_')
	}) == -1
}

// sessionFile strictly whitelists Codex's per-thread rollout JSONL files:
//   - sessions/<YYYY>/<MM>/<DD>/rollout-<ts>-<threadID>.jsonl
//   - archived_sessions/rollout-<ts>-<threadID>.jsonl
func sessionFile(name, threadID string) bool {
	if !validThreadID(threadID) {
		return false
	}
	if path.Clean(name) != name || strings.Contains(name, "\\") || strings.HasPrefix(name, "/") {
		return false
	}
	parts := strings.Split(name, "/")
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	base := parts[len(parts)-1]
	if !strings.HasPrefix(base, "rollout-") || !strings.HasSuffix(base, "-"+threadID+".jsonl") {
		return false
	}
	switch parts[0] {
	case "sessions":
		// Codex stores rollouts under sessions/YYYY/MM/DD/rollout-...-<threadID>.jsonl
		// (or directly under sessions/ in simplified layouts).
		return len(parts) >= 2 && len(parts) <= 5
	case "archived_sessions":
		return len(parts) == 2
	default:
		return false
	}
}

func captureSession(profileDir, threadID string) (*engine.Checkpoint, error) {
	if !validThreadID(threadID) || profileDir == "" {
		return nil, fmt.Errorf("codex: missing thread ID or dedicated profile for checkpoint")
	}
	files := make(map[string][]byte)
	var total int64
	found := false

	for _, subdir := range []string{"sessions", "archived_sessions"} {
		baseDir := filepath.Join(profileDir, subdir)
		err := filepath.WalkDir(baseDir, func(file string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				if errors.Is(walkErr, os.ErrNotExist) && file == baseDir {
					return nil
				}
				return walkErr
			}
			rel, err := filepath.Rel(profileDir, file)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if entry.IsDir() || !sessionFile(rel, threadID) {
				return nil
			}
			if !entry.Type().IsRegular() {
				return fmt.Errorf("codex: session state contains a non-regular file")
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			total += info.Size()
			if total > maxSessionArchiveSize {
				return fmt.Errorf("codex: session state exceeds %d bytes", maxSessionArchiveSize)
			}
			data, err := os.ReadFile(file)
			if err != nil {
				return err
			}
			files[rel] = data
			if len(data) > 0 {
				found = true
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("codex: snapshot native session: %w", err)
		}
	}
	if !found {
		return nil, fmt.Errorf("codex: native rollout transcript is missing")
	}

	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	if err := json.NewEncoder(zw).Encode(files); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	data, err := json.Marshal(sessionArchive{Version: 1, Archive: compressed.Bytes()})
	if err != nil {
		return nil, err
	}
	return &engine.Checkpoint{ProviderSessionID: threadID, Data: data}, nil
}

func restoreSession(profileDir string, cp *engine.Checkpoint) error {
	if cp == nil || len(cp.Data) == 0 {
		// Legacy checkpoints may rely on native state supplied in the base layer.
		return nil
	}
	if !validThreadID(cp.ProviderSessionID) {
		return fmt.Errorf("%w: invalid Codex thread ID", engine.ErrCheckpointIncompatible)
	}
	var archive sessionArchive
	if err := json.Unmarshal(cp.Data, &archive); err != nil || archive.Version != 1 {
		return fmt.Errorf("%w: invalid Codex session archive", engine.ErrCheckpointIncompatible)
	}
	zr, err := gzip.NewReader(bytes.NewReader(archive.Archive))
	if err != nil {
		return fmt.Errorf("%w: invalid compressed Codex session", engine.ErrCheckpointIncompatible)
	}
	defer zr.Close()

	// JSON base64-encodes file bytes; bound expanded representation against zip bombs.
	const maxJSONSize = 2 * maxSessionArchiveSize
	raw, err := io.ReadAll(io.LimitReader(zr, maxJSONSize+1))
	if err != nil || len(raw) > maxJSONSize {
		return fmt.Errorf("%w: corrupt or oversized Codex session", engine.ErrCheckpointIncompatible)
	}
	var files map[string][]byte
	if err := json.Unmarshal(raw, &files); err != nil {
		return fmt.Errorf("%w: invalid Codex session files", engine.ErrCheckpointIncompatible)
	}

	found := false
	var total int
	for name, data := range files {
		if !sessionFile(name, cp.ProviderSessionID) {
			return fmt.Errorf("%w: file outside Codex thread session", engine.ErrCheckpointIncompatible)
		}
		total += len(data)
		if total > maxSessionArchiveSize {
			return fmt.Errorf("%w: oversized Codex session files", engine.ErrCheckpointIncompatible)
		}
		if len(data) > 0 {
			found = true
		}
	}
	if !found {
		return fmt.Errorf("%w: Codex rollout transcript is missing", engine.ErrCheckpointIncompatible)
	}

	root, err := os.OpenRoot(profileDir)
	if err != nil {
		return err
	}
	defer root.Close()

	for name, data := range files {
		rel := filepath.FromSlash(name)
		if err := root.MkdirAll(filepath.Dir(rel), 0o700); err != nil {
			return fmt.Errorf("codex: restore session directory: %w", err)
		}
		f, err := root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
		if err != nil {
			return fmt.Errorf("codex: restore native session: %w", err)
		}
		_, writeErr := f.Write(normalizeRolloutReasoningContent(data))
		closeErr := f.Close()
		if writeErr != nil {
			return fmt.Errorf("codex: restore native session: %w", writeErr)
		}
		if closeErr != nil {
			return fmt.Errorf("codex: close restored session: %w", closeErr)
		}
	}
	return nil
}

// normalizeRolloutReasoningContent losslessly restores `"content": []` on
// persisted `reasoning` response items whose `content` field was omitted (or
// serialized as `null`) in Codex's rollout JSONL.
//
// Why this is needed (upstream bug: https://github.com/openai/codex/issues/47733):
// In codex-rs/protocol/src/models.rs, `ResponseItem::Reasoning.content` is
// annotated with `#[serde(default, skip_serializing_if = "should_serialize_reasoning_content")]`,
// where `should_serialize_reasoning_content` returns `true` for `Some(vec![])`
// (omitting `"content"`) but erroneously returns `false` for `None`:
//   - In-process, Responses SSE items without plaintext reasoning stay in memory
//     as `Some(vec![])`, so `"content"` is omitted on both outbound `/responses`
//     requests and written `rollout-*.jsonl` lines.
//   - On process restart (`thread/resume` / `thread/fork`), Codex deserializes
//     the omitted `"content"` field as `None`; subsequent `POST /responses`
//     requests then serialize `"content": null` alongside `"encrypted_content"`,
//     which strict Responses API proxies/providers reject with HTTP 400.
//
// Re-populating `"content": []` on restore reproduces Codex's original in-memory
// `Some(vec![])` state without disabling reasoning or dropping `encrypted_content`.
// Non-reasoning lines and reasoning items that already contain plaintext content
// are passed through byte-for-byte untouched.
func normalizeRolloutReasoningContent(data []byte) []byte {
	if !bytes.Contains(data, []byte(`"reasoning"`)) || !bytes.Contains(data, []byte(`"response_item"`)) {
		return data
	}

	var out bytes.Buffer
	out.Grow(len(data))
	modified := false

	for rem := data; len(rem) > 0; {
		var line []byte
		hasNL := false
		if idx := bytes.IndexByte(rem, '\n'); idx >= 0 {
			line = rem[:idx]
			rem = rem[idx+1:]
			hasNL = true
		} else {
			line = rem
			rem = nil
		}

		// Preserve CRLF if present, though Codex writes LF.
		trimmedLine := line
		hasCR := false
		if len(trimmedLine) > 0 && trimmedLine[len(trimmedLine)-1] == '\r' {
			trimmedLine = trimmedLine[:len(trimmedLine)-1]
			hasCR = true
		}

		if normalized, ok := normalizeReasoningJSONLLine(trimmedLine); ok {
			out.Write(normalized)
			modified = true
		} else {
			out.Write(trimmedLine)
		}
		if hasCR {
			out.WriteByte('\r')
		}
		if hasNL {
			out.WriteByte('\n')
		}
	}

	if !modified {
		return data
	}
	return out.Bytes()
}

func normalizeReasoningJSONLLine(line []byte) ([]byte, bool) {
	if !bytes.Contains(line, []byte(`"reasoning"`)) || !bytes.Contains(line, []byte(`"response_item"`)) {
		return nil, false
	}

	var entry map[string]json.RawMessage
	if err := json.Unmarshal(line, &entry); err != nil {
		return nil, false
	}
	var entryType string
	if err := json.Unmarshal(entry["type"], &entryType); err != nil || entryType != "response_item" {
		return nil, false
	}

	var payload map[string]json.RawMessage
	if err := json.Unmarshal(entry["payload"], &payload); err != nil {
		return nil, false
	}
	var payloadType string
	if err := json.Unmarshal(payload["type"], &payloadType); err != nil || payloadType != "reasoning" {
		return nil, false
	}

	if rawContent, exists := payload["content"]; exists && !bytes.Equal(bytes.TrimSpace(rawContent), []byte("null")) {
		return nil, false
	}

	payload["content"] = json.RawMessage("[]")
	encodedPayload, err := json.Marshal(payload)
	if err != nil {
		return nil, false
	}
	entry["payload"] = encodedPayload
	encodedEntry, err := json.Marshal(entry)
	if err != nil {
		return nil, false
	}
	return encodedEntry, true
}
