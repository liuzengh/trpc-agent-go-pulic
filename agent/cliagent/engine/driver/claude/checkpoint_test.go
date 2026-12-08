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
	"errors"
	"os"
	"path/filepath"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
)

func TestCheckpointRestoresOnlyNativeSessionFiles(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000001"
	transcript, err := os.ReadFile("testdata/golden/session_transcript.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	profile := t.TempDir()
	files := map[string][]byte{
		"projects/-workspace/" + id + ".jsonl":                       transcript,
		"projects/-workspace/" + id + "/subagents/agent-1.jsonl":     transcript,
		"projects/-workspace/" + id + "/subagents/agent-1.meta.json": []byte(`{"agentType":"Explore"}`),
		"projects/-workspace/unrelated-session.jsonl":                []byte("unrelated conversation"),
		".credentials.json": []byte("credential-must-not-be-copied"),
		"settings.json":     []byte("configuration-must-not-be-copied"),
	}
	for name, data := range files {
		full := filepath.Join(profile, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cp, err := captureSession(profile, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(profile); err != nil {
		t.Fatal(err)
	}
	restored := t.TempDir()
	if err := restoreSession(restored, cp); err != nil {
		t.Fatal(err)
	}
	for name, want := range files {
		got, err := os.ReadFile(filepath.Join(restored, filepath.FromSlash(name)))
		if !sessionFile(name, id) {
			if !errors.Is(err, os.ErrNotExist) {
				t.Errorf("unrelated file restored: %s", name)
			}
			continue
		}
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("native session file changed: %s (%v)", name, err)
		}
	}
}

func archiveCheckpoint(t *testing.T, files map[string][]byte) *engine.Checkpoint {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if err := json.NewEncoder(zw).Encode(files); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(sessionArchive{Version: 1, Archive: buf.Bytes()})
	if err != nil {
		t.Fatal(err)
	}
	return &engine.Checkpoint{ProviderSessionID: "session-1", Data: raw}
}

func TestCheckpointRejectsFilesOutsideSession(t *testing.T) {
	for _, name := range []string{
		"../escape", "/tmp/escape", "projects/../session-1.jsonl",
		"projects/-workspace/session-1/../../settings.json",
		"projects/-workspace/other-session.jsonl", "settings.json",
		"projects/-workspace/session-1/..\\escape",
	} {
		t.Run(name, func(t *testing.T) {
			cp := archiveCheckpoint(t, map[string][]byte{
				"projects/-workspace/session-1.jsonl": []byte("native transcript"),
				name:                                  []byte("unexpected"),
			})
			if err := restoreSession(t.TempDir(), cp); !errors.Is(err, engine.ErrCheckpointIncompatible) {
				t.Fatalf("expected incompatible checkpoint for %q, got %v", name, err)
			}
		})
	}
}

func TestCheckpointRejectsMissingOrCorruptTranscript(t *testing.T) {
	if _, err := captureSession(t.TempDir(), "session-1"); err == nil {
		t.Fatal("missing native transcript produced a checkpoint")
	}
	for _, raw := range []string{`{`, `{"claude_session_version":2}`, `{"claude_session_version":1,"archive_gzip":"YmFk"}`} {
		cp := &engine.Checkpoint{ProviderSessionID: "session-1", Data: json.RawMessage(raw)}
		if err := restoreSession(t.TempDir(), cp); !errors.Is(err, engine.ErrCheckpointIncompatible) {
			t.Fatalf("invalid archive accepted: %s (%v)", raw, err)
		}
	}
	cp := archiveCheckpoint(t, map[string][]byte{"projects/-workspace/session-1/subagents/agent-1.jsonl": []byte("subagent only")})
	if err := restoreSession(t.TempDir(), cp); !errors.Is(err, engine.ErrCheckpointIncompatible) {
		t.Fatalf("archive without main conversation accepted: %v", err)
	}
}

func TestCheckpointDoesNotFollowExternalSymlink(t *testing.T) {
	profile, outside := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(profile, "projects")); err != nil {
		t.Fatal(err)
	}
	cp := archiveCheckpoint(t, map[string][]byte{"projects/-workspace/session-1.jsonl": []byte("native transcript")})
	if err := restoreSession(profile, cp); err == nil {
		t.Fatal("restored session outside the dedicated profile")
	}
	entries, err := os.ReadDir(outside)
	if err != nil || len(entries) != 0 {
		t.Fatalf("outside directory changed: %v %v", entries, err)
	}
}
