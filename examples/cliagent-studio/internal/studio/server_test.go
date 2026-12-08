//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package studio_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
	"trpc.group/trpc-go/trpc-agent-go/examples/cliagent-studio/internal/studio"
)

func TestMain(m *testing.M) {
	studio.MaybeRunDemoCLI()
	os.Exit(m.Run())
}

func initTempGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
	}
	run("init")
	run("config", "user.email", "studio@example.com")
	run("config", "user.name", "Studio Test")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Sample Repo\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	run("add", ".")
	run("commit", "-m", "initial")
	return dir
}

func TestStudioEmptyThreadCollections(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	workspace := t.TempDir()
	var threadID string
	assertEmptyCollections := func(t *testing.T, snap studio.ThreadSnapshot) {
		t.Helper()
		if snap.Events == nil || len(snap.Events) != 0 {
			t.Errorf("events must decode as an empty array, got %#v", snap.Events)
		}
		if snap.Notes == nil || len(snap.Notes) != 0 {
			t.Errorf("notes must decode as an empty array, got %#v", snap.Notes)
		}
		if snap.Checklist == nil || len(snap.Checklist) != 0 {
			t.Errorf("checklist must decode as an empty array, got %#v", snap.Checklist)
		}
	}

	for _, phase := range []string{"created", "reloaded"} {
		t.Run(phase, func(t *testing.T) {
			mgr, err := studio.NewManager(ctx, studio.Config{
				DataDir:          dataDir,
				DefaultWorkspace: workspace,
			})
			if err != nil {
				t.Fatalf("NewManager: %v", err)
			}
			defer mgr.Close(ctx)
			ts := httptest.NewServer(studio.NewServer(mgr, nil))
			defer ts.Close()

			if phase == "created" {
				var created studio.ThreadSnapshot
				postJSON(t, ts.URL+"/api/threads", map[string]any{
					"project_id": mgr.ListProjects()[0].ID,
					"driver_id":  "cursor-acp",
				}, &created)
				threadID = created.ID
				assertEmptyCollections(t, created)
			}

			var snap studio.ThreadSnapshot
			getJSON(t, ts.URL+"/api/threads/"+threadID, &snap)
			assertEmptyCollections(t, snap)

			for _, endpoint := range []string{"/api/threads", "/api/bootstrap"} {
				var body struct {
					Threads []studio.ThreadSnapshot `json:"threads"`
				}
				getJSON(t, ts.URL+endpoint, &body)
				if len(body.Threads) != 1 {
					t.Fatalf("%s: expected one thread, got %d", endpoint, len(body.Threads))
				}
				assertEmptyCollections(t, body.Threads[0])
			}

			sseCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/api/threads/"+threadID+"/events", nil)
			if err != nil {
				t.Fatalf("SSE request: %v", err)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("SSE connect: %v", err)
			}
			defer resp.Body.Close()
			line, err := bufio.NewReader(resp.Body).ReadString('\n')
			if err != nil {
				t.Fatalf("read initial SSE snapshot: %v", err)
			}
			var msg studio.SSEMessage
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &msg); err != nil {
				t.Fatalf("decode SSE snapshot: %v", err)
			}
			if msg.Kind != "thread_updated" || msg.Thread == nil {
				t.Fatalf("expected initial thread snapshot, got %+v", msg)
			}
			assertEmptyCollections(t, *msg.Thread)
		})
	}
}

func TestStudioEndToEndWorktreeMCPHITLAndCheckpointRecovery(t *testing.T) {
	ctx := context.Background()
	repoDir := initTempGitRepo(t)
	dataDir := t.TempDir()

	mgr, err := studio.NewManager(ctx, studio.Config{
		DataDir:          dataDir,
		DefaultWorkspace: repoDir,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close(ctx)

	ts := httptest.NewServer(studio.NewServer(mgr, nil))
	defer ts.Close()

	// 1. Bootstrap returns auto-registered git project & drivers.
	var boot struct {
		Projects []studio.Project     `json:"projects"`
		Drivers  []studio.DriverEntry `json:"drivers"`
	}
	getJSON(t, ts.URL+"/api/bootstrap", &boot)
	if len(boot.Projects) != 1 || !boot.Projects[0].IsGitRepo {
		t.Fatalf("expected 1 git project, got %+v", boot.Projects)
	}
	if len(boot.Drivers) < 4 {
		t.Fatalf("expected >=4 registered drivers, got %d", len(boot.Drivers))
	}

	// 2. Inspect endpoint returns valid InspectReport for demo-studio.
	var insp struct {
		Reports []engine.InspectReport `json:"reports"`
	}
	getJSON(t, ts.URL+"/api/inspect", &insp)
	if len(insp.Reports) == 0 || !insp.Reports[0].Installed {
		t.Fatalf("unexpected inspect reports: %+v", insp.Reports)
	}

	// 3. Create Thread with isolated git worktree + Host Tools enabled.
	var thr studio.ThreadSnapshot
	postJSON(t, ts.URL+"/api/threads", map[string]any{
		"project_id":        boot.Projects[0].ID,
		"title":             "Verify Engine",
		"driver_id":         studio.DemoDriverID,
		"create_worktree":   true,
		"enable_host_tools": true,
		"permission_mode":   "supervised",
	}, &thr)
	if !thr.IsWorktree || thr.Branch == "" {
		t.Fatalf("expected isolated worktree thread, got %+v", thr)
	}

	// 4. Send turn that invokes Loopback MCP HostTools + writes a real file for Git Diff!
	ch, unsub := mgr.Subscribe(thr.ID)
	defer unsub()

	postJSON(t, ts.URL+"/api/threads/"+thr.ID+"/turns", map[string]any{
		"prompt": "Generate code file and save studio note",
	}, &thr)

	waitForThreadStatus(t, ch, "idle", 10*time.Second)

	var afterT1 studio.ThreadSnapshot
	getJSON(t, ts.URL+"/api/threads/"+thr.ID, &afterT1)
	if afterT1.ActivePID <= 0 || afterT1.Checkpoint == nil {
		t.Fatalf("expected active PID and reusable checkpoint, got pid=%d cp=%v", afterT1.ActivePID, afterT1.Checkpoint)
	}
	if len(afterT1.Notes) == 0 || len(afterT1.Checklist) == 0 {
		t.Fatalf("expected Loopback MCP HostTools to populate Notes & Checklist, got notes=%d chk=%d", len(afterT1.Notes), len(afterT1.Checklist))
	}

	// Verify Git Diff endpoint detects the newly written hello_studio.go inside the worktree!
	var gitDiff studio.GitStatusSummary
	getJSON(t, ts.URL+"/api/threads/"+thr.ID+"/git/diff", &gitDiff)
	if !gitDiff.IsGitRepo || len(gitDiff.Files) == 0 || !strings.Contains(gitDiff.RawDiff, "hello_studio.go") {
		t.Fatalf("expected git diff for hello_studio.go, got %+v", gitDiff)
	}

	// 5. Trigger HITL approval & respond via REST API.
	postJSON(t, ts.URL+"/api/threads/"+thr.ID+"/turns", map[string]any{
		"prompt": "Trigger HITL approval",
	}, &thr)

	reqID := waitForDecisionRequest(t, ch, 10*time.Second)
	var okResp map[string]bool
	postJSON(t, ts.URL+"/api/threads/"+thr.ID+"/respond", map[string]any{
		"request_id": reqID,
		"response":   map[string]any{"outcome": "allow", "message": "approved-in-test"},
	}, &okResp)

	waitForThreadStatus(t, ch, "idle", 10*time.Second)

	var afterT2 studio.ThreadSnapshot
	getJSON(t, ts.URL+"/api/threads/"+thr.ID, &afterT2)
	if afterT2.ActivePID != afterT1.ActivePID {
		t.Fatalf("expected persistent same-PID reuse across turns: %d != %d", afterT1.ActivePID, afterT2.ActivePID)
	}

	// 6. Kill resident process and send another turn -> recovers cleanly via Checkpoint with new PID!
	postJSON(t, ts.URL+"/api/threads/"+thr.ID+"/kill-process", map[string]any{}, &afterT2)
	if afterT2.ActivePID != 0 {
		t.Fatalf("expected ActivePID=0 after kill-process, got %d", afterT2.ActivePID)
	}
	waitForThreadStatus(t, ch, "idle", 2*time.Second) // drain kill-process update

	postJSON(t, ts.URL+"/api/threads/"+thr.ID+"/turns", map[string]any{
		"prompt": "Continue after kill",
	}, &thr)
	waitForThreadStatus(t, ch, "running", 5*time.Second)
	waitForThreadStatus(t, ch, "idle", 10*time.Second)

	var afterT3 studio.ThreadSnapshot
	getJSON(t, ts.URL+"/api/threads/"+thr.ID, &afterT3)
	if afterT3.ActivePID == 0 || afterT3.ActivePID == afterT1.ActivePID {
		t.Fatalf("expected new PID after process recovery: old=%d new=%d", afterT1.ActivePID, afterT3.ActivePID)
	}
	if afterT3.Checkpoint.ProviderSessionID != afterT1.Checkpoint.ProviderSessionID {
		t.Fatalf("expected preserved ProviderSessionID across recovery: %q != %q",
			afterT3.Checkpoint.ProviderSessionID, afterT1.Checkpoint.ProviderSessionID)
	}
}

func waitForThreadStatus(t *testing.T, ch <-chan studio.SSEMessage, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case msg := <-ch:
			if msg.Kind == "thread_updated" && msg.Thread != nil && msg.Thread.Status == want {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for thread status %q", want)
		}
	}
}

func waitForDecisionRequest(t *testing.T, ch <-chan studio.SSEMessage, timeout time.Duration) string {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case msg := <-ch:
			if msg.Kind == "event" && msg.Event != nil && msg.Event.Type == "decision.requested" {
				var p struct {
					Request struct {
						RequestID string `json:"request_id"`
					} `json:"request"`
				}
				if json.Unmarshal(msg.Event.Payload, &p) == nil && p.Request.RequestID != "" {
					return p.Request.RequestID
				}
			}
		case <-deadline:
			t.Fatal("timed out waiting for decision.requested event")
		}
	}
}

func getJSON(t *testing.T, url string, out any) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		t.Fatalf("GET %s status %d", url, resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		t.Fatalf("decode %s: %v", url, err)
	}
}

func postJSON(t *testing.T, url string, body any, out any) {
	t.Helper()
	raw, _ := json.Marshal(body)
	resp, err := http.Post(url, "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		var errBody bytes.Buffer
		_, _ = errBody.ReadFrom(resp.Body)
		t.Fatalf("POST %s status %d: %s", url, resp.StatusCode, errBody.String())
	}
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatalf("decode %s: %v", url, err)
		}
	}
}
