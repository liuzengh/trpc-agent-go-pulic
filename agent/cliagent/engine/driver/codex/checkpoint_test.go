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
	"os"
	"path/filepath"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
)

func archiveCheckpoint(t *testing.T, threadID string, files map[string][]byte) *engine.Checkpoint {
	t.Helper()
	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	if err := json.NewEncoder(zw).Encode(files); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(sessionArchive{Version: 1, Archive: compressed.Bytes()})
	if err != nil {
		t.Fatal(err)
	}
	return &engine.Checkpoint{ProviderSessionID: threadID, Data: data}
}

func TestCodexCheckpointCapturesOnlyTargetThreadRollout(t *testing.T) {
	src := t.TempDir()
	threadID := "01a25158-d07a-7780-8ee6-fdaa3660a997"
	rolloutRel := "sessions/2026/12/08/rollout-2026-12-08T00-31-44-" + threadID + ".jsonl"

	write := func(rel, content string) {
		full := filepath.Join(src, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	write(rolloutRel, `{"type":"session_meta","payload":{"id":"`+threadID+`"}}`+"\n")
	write("sessions/2026/12/08/rollout-2026-12-08T00-31-44-other-thread.jsonl", `{"other":true}`)
	write("auth.json", `{"OPENAI_API_KEY":"sk-secret-must-never-be-captured"}`)
	write("config.toml", `model = "gpt-6-luna"`)
	write("state_5.sqlite", "sqlite-binary-data")
	write("state_5.sqlite-wal", "wal-data")
	write("thread_history_1.sqlite", "history-db")

	cp, err := captureSession(src, threadID)
	if err != nil {
		t.Fatalf("captureSession: %v", err)
	}
	if len(cp.Data) == 0 {
		t.Fatal("expected non-empty checkpoint data")
	}

	dst := t.TempDir()
	if err := restoreSession(dst, cp); err != nil {
		t.Fatalf("restoreSession: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(dst, filepath.FromSlash(rolloutRel)))
	if err != nil {
		t.Fatalf("restored rollout missing: %v", err)
	}
	if !bytes.Contains(got, []byte(threadID)) {
		t.Fatalf("unexpected restored content: %q", string(got))
	}

	// Ensure auth, config, sqlite DBs, and other threads were NOT captured or restored.
	for _, excluded := range []string{
		"auth.json",
		"config.toml",
		"state_5.sqlite",
		"state_5.sqlite-wal",
		"thread_history_1.sqlite",
		"sessions/2026/12/08/rollout-2026-12-08T00-31-44-other-thread.jsonl",
	} {
		if _, err := os.Stat(filepath.Join(dst, filepath.FromSlash(excluded))); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("excluded file %q leaked into restored profile", excluded)
		}
	}
}

func TestCodexCheckpointRejectsTraversalAndForeignFiles(t *testing.T) {
	threadID := "thr-safe-1"
	badPaths := []string{
		"../escape.jsonl",
		"sessions/../../escape.jsonl",
		"/etc/passwd",
		`sessions\2026\12\08\rollout-1-thr-safe-1.jsonl`,
		"auth.json",
		"state_5.sqlite",
		"sessions/2026/12/08/rollout-1-other-thread.jsonl",
		"sessions/2026/12/08/not-a-rollout-thr-safe-1.jsonl",
	}
	for _, p := range badPaths {
		t.Run(p, func(t *testing.T) {
			cp := archiveCheckpoint(t, threadID, map[string][]byte{p: []byte("bad")})
			if err := restoreSession(t.TempDir(), cp); !errors.Is(err, engine.ErrCheckpointIncompatible) {
				t.Fatalf("expected ErrCheckpointIncompatible for %q, got %v", p, err)
			}
		})
	}
}

func TestCodexCheckpointRejectsMissingOrCorruptArchive(t *testing.T) {
	if _, err := captureSession(t.TempDir(), "thr-1"); err == nil {
		t.Fatal("missing rollout transcript should fail capture")
	}
	for _, raw := range []string{`{`, `{"codex_session_version":2}`, `{"codex_session_version":1,"archive_gzip":"YmFk"}`} {
		cp := &engine.Checkpoint{ProviderSessionID: "thr-1", Data: json.RawMessage(raw)}
		if err := restoreSession(t.TempDir(), cp); !errors.Is(err, engine.ErrCheckpointIncompatible) {
			t.Fatalf("invalid archive accepted: %s (%v)", raw, err)
		}
	}
	// Empty legacy checkpoint data succeeds (base layer fallback).
	if err := restoreSession(t.TempDir(), &engine.Checkpoint{ProviderSessionID: "thr-1"}); err != nil {
		t.Fatalf("empty legacy checkpoint should be allowed: %v", err)
	}
}

func TestCodexCheckpointDoesNotFollowExternalSymlink(t *testing.T) {
	prof, outside := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(prof, "sessions")); err != nil {
		t.Fatal(err)
	}
	cp := archiveCheckpoint(t, "thr-1", map[string][]byte{
		"sessions/2026/12/08/rollout-1-thr-1.jsonl": []byte(`{"ok":true}`),
	})
	if err := restoreSession(prof, cp); err == nil {
		t.Fatal("restored rollout outside dedicated profile via symlink")
	}
	entries, err := os.ReadDir(outside)
	if err != nil || len(entries) != 0 {
		t.Fatalf("outside directory mutated: %v %v", entries, err)
	}
}

func TestCodexCheckpointNormalizesReasoningContentOnRestore(t *testing.T) {
	threadID := "thr-reason-1"
	rolloutRel := "sessions/2026/12/08/rollout-2026-12-08T10-50-00-" + threadID + ".jsonl"

	// Include a >100 KiB non-reasoning line to ensure large rollout entries are handled
	// without bufio.Scanner token limits and preserved byte-for-byte.
	bigText := bytes.Repeat([]byte("a"), 128*1024)
	metaLine := `{"type":"session_meta","payload":{"id":"` + threadID + `"}}`
	bigMsgLine := `{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"` + string(bigText) + `"}]}}`
	omittedReasoning := `{"type":"response_item","payload":{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"enc_1"}}`
	nullReasoning := `{"type":"response_item","payload":{"type":"reasoning","id":"rs_2","summary":[],"content":null,"encrypted_content":"enc_2"}}`
	populatedReasoning := `{"type":"response_item","payload":{"type":"reasoning","id":"rs_3","summary":[],"content":[{"type":"reasoning_text","text":"keep me"}],"encrypted_content":"enc_3"}}`

	rawRollout := metaLine + "\n" + bigMsgLine + "\n" + omittedReasoning + "\n" + nullReasoning + "\n" + populatedReasoning + "\n"
	cp := archiveCheckpoint(t, threadID, map[string][]byte{rolloutRel: []byte(rawRollout)})

	dst := t.TempDir()
	if err := restoreSession(dst, cp); err != nil {
		t.Fatalf("restoreSession: %v", err)
	}

	gotBytes, err := os.ReadFile(filepath.Join(dst, filepath.FromSlash(rolloutRel)))
	if err != nil {
		t.Fatalf("read restored rollout: %v", err)
	}
	lines := bytes.Split(bytes.TrimSuffix(gotBytes, []byte("\n")), []byte("\n"))
	if len(lines) != 5 {
		t.Fatalf("expected 5 lines, got %d", len(lines))
	}

	// Non-reasoning and already-populated reasoning lines stay byte-for-byte identical.
	if string(lines[0]) != metaLine {
		t.Fatalf("meta line altered: %s", string(lines[0]))
	}
	if string(lines[1]) != bigMsgLine {
		t.Fatal("large non-reasoning line was altered")
	}
	if string(lines[4]) != populatedReasoning {
		t.Fatalf("populated reasoning line was altered: %s", string(lines[4]))
	}

	// Both omitted-content and null-content reasoning items receive `"content": []`
	// while keeping their id and encrypted_content intact.
	for idx, wantID := range map[int]string{2: "rs_1", 3: "rs_2"} {
		var entry struct {
			Type    string `json:"type"`
			Payload struct {
				Type             string            `json:"type"`
				ID               string            `json:"id"`
				Content          json.RawMessage   `json:"content"`
				EncryptedContent string            `json:"encrypted_content"`
				Summary          []json.RawMessage `json:"summary"`
			} `json:"payload"`
		}
		if err := json.Unmarshal(lines[idx], &entry); err != nil {
			t.Fatalf("unmarshal line %d: %v", idx, err)
		}
		if entry.Type != "response_item" || entry.Payload.Type != "reasoning" || entry.Payload.ID != wantID {
			t.Fatalf("line %d unexpected metadata: %+v", idx, entry)
		}
		if string(bytes.TrimSpace(entry.Payload.Content)) != "[]" {
			t.Fatalf("line %d expected content=[], got %q", idx, string(entry.Payload.Content))
		}
		if entry.Payload.EncryptedContent == "" {
			t.Fatalf("line %d lost encrypted_content", idx)
		}
	}
}
