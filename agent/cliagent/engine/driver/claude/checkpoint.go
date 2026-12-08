//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package claude

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
)

// Native transcripts must outlive the disposable profile. Keep only this
// conversation's files in the caller-owned checkpoint, never auth or settings.
const maxSessionArchiveSize = 64 << 20

type sessionArchive struct {
	Version int    `json:"claude_session_version"`
	Archive []byte `json:"archive_gzip"`
}

func validSessionID(id string) bool {
	return id != "" && strings.IndexFunc(id, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_')
	}) == -1
}

func sessionFile(name, sessionID string) bool {
	if path.Clean(name) != name || strings.Contains(name, "\\") {
		return false
	}
	parts := strings.Split(name, "/")
	if len(parts) < 3 || parts[0] != "projects" || parts[1] == "" || parts[1] == "." || parts[1] == ".." {
		return false
	}
	return len(parts) == 3 && parts[2] == sessionID+".jsonl" || len(parts) > 3 && parts[2] == sessionID
}

func captureSession(profileDir, sessionID string) (*engine.Checkpoint, error) {
	if !validSessionID(sessionID) || profileDir == "" {
		return nil, fmt.Errorf("claude: missing session ID or dedicated profile for checkpoint")
	}
	files := make(map[string][]byte)
	var total int64
	mainFound := false
	err := filepath.WalkDir(filepath.Join(profileDir, "projects"), func(file string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(profileDir, file)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if entry.IsDir() || !sessionFile(rel, sessionID) {
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("claude: session state contains a non-regular file")
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		if total > maxSessionArchiveSize {
			return fmt.Errorf("claude: session state exceeds %d bytes", maxSessionArchiveSize)
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		files[rel] = data
		if len(strings.Split(rel, "/")) == 3 && len(data) > 0 {
			mainFound = true
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("claude: snapshot native session: %w", err)
	}
	if !mainFound {
		return nil, fmt.Errorf("claude: native conversation transcript is missing")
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
	return &engine.Checkpoint{ProviderSessionID: sessionID, Data: data}, nil
}

func restoreSession(profileDir string, cp *engine.Checkpoint) error {
	if cp == nil || len(cp.Data) == 0 {
		// Legacy checkpoints may rely on native state supplied in the base layer.
		return nil
	}
	if !validSessionID(cp.ProviderSessionID) {
		return fmt.Errorf("%w: invalid Claude session ID", engine.ErrCheckpointIncompatible)
	}
	var archive sessionArchive
	if err := json.Unmarshal(cp.Data, &archive); err != nil || archive.Version != 1 {
		return fmt.Errorf("%w: invalid Claude session archive", engine.ErrCheckpointIncompatible)
	}
	zr, err := gzip.NewReader(bytes.NewReader(archive.Archive))
	if err != nil {
		return fmt.Errorf("%w: invalid compressed Claude session", engine.ErrCheckpointIncompatible)
	}
	defer zr.Close()
	// JSON base64-encodes native file bytes. Bound the expanded representation too.
	const maxJSONSize = 2 * maxSessionArchiveSize
	raw, err := io.ReadAll(io.LimitReader(zr, maxJSONSize+1))
	if err != nil || len(raw) > maxJSONSize {
		return fmt.Errorf("%w: corrupt or oversized Claude session", engine.ErrCheckpointIncompatible)
	}
	var files map[string][]byte
	if err := json.Unmarshal(raw, &files); err != nil {
		return fmt.Errorf("%w: invalid Claude session files", engine.ErrCheckpointIncompatible)
	}
	mainFound := false
	var total int
	for name, data := range files {
		if !sessionFile(name, cp.ProviderSessionID) {
			return fmt.Errorf("%w: file outside Claude session", engine.ErrCheckpointIncompatible)
		}
		total += len(data)
		if total > maxSessionArchiveSize {
			return fmt.Errorf("%w: oversized Claude session files", engine.ErrCheckpointIncompatible)
		}
		if len(strings.Split(name, "/")) == 3 && len(data) > 0 {
			mainFound = true
		}
	}
	if !mainFound {
		return fmt.Errorf("%w: Claude conversation transcript is missing", engine.ErrCheckpointIncompatible)
	}
	root, err := os.OpenRoot(profileDir)
	if err != nil {
		return err
	}
	defer root.Close()
	for name, data := range files {
		name = filepath.FromSlash(name)
		if err := root.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			return fmt.Errorf("claude: restore session directory: %w", err)
		}
		file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
		if err != nil {
			return fmt.Errorf("claude: restore native session: %w", err)
		}
		_, writeErr := file.Write(data)
		closeErr := file.Close()
		if writeErr != nil {
			return fmt.Errorf("claude: restore native session: %w", writeErr)
		}
		if closeErr != nil {
			return fmt.Errorf("claude: close restored session: %w", closeErr)
		}
	}
	return nil
}
