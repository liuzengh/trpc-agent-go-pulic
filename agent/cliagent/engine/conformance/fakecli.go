//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package conformance

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// EnvFakeCLI switches the test binary into re-exec Fake CLI child mode.
	EnvFakeCLI = "CLIAGENT_FAKE_CLI"
	// EnvFakeProfileDir is the isolated Dedicated Profile directory env key for FakeDriver.
	EnvFakeProfileDir = "CLIAGENT_FAKE_PROFILE_DIR"
	// EnvFakeScenario optionally pins a startup scenario (e.g. "hang_init").
	EnvFakeScenario = "CLIAGENT_FAKE_SCENARIO"
	// EnvFakeGoldenFile optionally points to a NDJSON golden transcript for replay mode.
	EnvFakeGoldenFile = "CLIAGENT_FAKE_GOLDEN_FILE"
)

type fakeInbound struct {
	Type       string `json:"type"`
	SessionID  string `json:"session_id,omitempty"`
	Prompt     string `json:"prompt,omitempty"`
	Model      string `json:"model,omitempty"`
	Permission string `json:"permission,omitempty"`
	RequestID  string `json:"request_id,omitempty"`
	Outcome    string `json:"outcome,omitempty"`
	Message    string `json:"message,omitempty"`
	Priority   string `json:"priority,omitempty"`
}

type fakeOutbound struct {
	Type              string          `json:"type"`
	ProviderSessionID string          `json:"provider_session_id,omitempty"`
	PID               int             `json:"pid,omitempty"`
	Delta             string          `json:"delta,omitempty"`
	CallID            string          `json:"call_id,omitempty"`
	ToolName          string          `json:"tool_name,omitempty"`
	Input             json.RawMessage `json:"input,omitempty"`
	Output            json.RawMessage `json:"output,omitempty"`
	Status            string          `json:"status,omitempty"`
	SubagentID        string          `json:"subagent_id,omitempty"`
	RequestID         string          `json:"request_id,omitempty"`
	Kind              string          `json:"kind,omitempty"`
	Title             string          `json:"title,omitempty"`
	ActiveBG          int             `json:"active_bg,omitempty"`
	FailureKind       string          `json:"failure_kind,omitempty"`
	Code              string          `json:"code,omitempty"`
	Message           string          `json:"message,omitempty"`
	ResetAt           string          `json:"reset_at,omitempty"`
	Disposition       string          `json:"disposition,omitempty"`
	GrandchildPID     int             `json:"grandchild_pid,omitempty"`
}

// MaybeRunFakeCLI checks if the current process was re-executed as a Fake CLI
// subprocess (or Golden Transcript replay subprocess). Call this at the top of
// TestMain before m.Run().
func MaybeRunFakeCLI() {
	mode := os.Getenv(EnvFakeCLI)
	if mode == "" {
		return
	}
	switch mode {
	case "scripted":
		os.Exit(runScriptedFakeCLI())
	case "golden":
		os.Exit(runGoldenReplayCLI())
	default:
		os.Exit(2)
	}
}

func runGoldenReplayCLI() int {
	goldenPath := os.Getenv(EnvFakeGoldenFile)
	if goldenPath == "" {
		fmt.Fprintln(os.Stderr, "missing CLIAGENT_FAKE_GOLDEN_FILE")
		return 2
	}
	data, err := os.ReadFile(goldenPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "read golden file: %v\n", err)
		return 2
	}
	workDir, _ := os.Getwd()
	profileDir := os.Getenv(EnvFakeProfileDir)
	content := strings.ReplaceAll(string(data), "<workspace>", workDir)
	content = strings.ReplaceAll(content, "<profile>", profileDir)

	// Drain stdin in background so parent writes never block.
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
	}()

	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fmt.Fprintln(os.Stdout, line)
	}
	return 0
}

func runScriptedFakeCLI() int {
	if os.Getenv(EnvFakeScenario) == "hang_init" {
		// Block forever until killed (for StartupTimeout / pre-TurnStarted cancel tests).
		select {}
	}

	var writeMu sync.Mutex
	send := func(msg fakeOutbound) {
		b, _ := json.Marshal(msg)
		writeMu.Lock()
		_, _ = os.Stdout.Write(append(b, '\n'))
		writeMu.Unlock()
	}

	providerSessID := fmt.Sprintf("fake-prov-%d", os.Getpid())
	model := "fake-model-v1"
	permMode := "default"

	var (
		mu          sync.Mutex
		decisionChs = make(map[string]chan fakeInbound)
		steerCh     = make(chan fakeInbound, 8)
		softCancel  = make(chan struct{}, 4)
		turnWG      sync.WaitGroup
	)

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	for scanner.Scan() {
		var in fakeInbound
		if err := json.Unmarshal(scanner.Bytes(), &in); err != nil {
			continue
		}
		switch in.Type {
		case "init":
			if in.SessionID != "" {
				providerSessID = in.SessionID
			}
			send(fakeOutbound{Type: "init_ok", ProviderSessionID: providerSessID, PID: os.Getpid()})

		case "set_model":
			model = in.Model
			send(fakeOutbound{Type: "control_ok", Message: "model=" + model})

		case "set_permission":
			permMode = in.Permission
			send(fakeOutbound{Type: "control_ok", Message: "permission=" + permMode})

		case "decision_response":
			mu.Lock()
			ch := decisionChs[in.RequestID]
			delete(decisionChs, in.RequestID)
			mu.Unlock()
			if ch != nil {
				ch <- in
			}

		case "steer":
			select {
			case steerCh <- in:
			default:
			}

		case "interrupt":
			select {
			case softCancel <- struct{}{}:
			default:
			}

		case "turn":
			prompt := in.Prompt
			if in.Model != "" {
				model = in.Model
			}
			turnWG.Add(1)
			go func() {
				defer turnWG.Done()
				handleScriptedTurn(prompt, providerSessID, model, permMode, send, &mu, decisionChs, steerCh, softCancel)
			}()
		}
	}
	turnWG.Wait()
	return 0
}

func handleScriptedTurn(
	prompt string,
	providerSessID string,
	model string,
	permMode string,
	send func(fakeOutbound),
	mu *sync.Mutex,
	decisionChs map[string]chan fakeInbound,
	steerCh <-chan fakeInbound,
	softCancel <-chan struct{},
) {
	pid := os.Getpid()
	send(fakeOutbound{Type: "turn_started", ProviderSessionID: providerSessID, PID: pid, Message: model})

	switch {
	case strings.HasPrefix(prompt, "SCENARIO:ENV_AUDIT"):
		// Report presence of specific host secret and explicit auth env keys.
		keys := []string{
			"HOST_SUPER_SECRET",
			"ANTHROPIC_API_KEY",
			"OPENAI_API_KEY",
			"FAKE_API_KEY",
			"FAKE_AUTH_TOKEN",
			EnvFakeProfileDir,
		}
		envMap := make(map[string]string)
		for _, k := range keys {
			if v, ok := os.LookupEnv(k); ok {
				envMap[k] = v
			}
		}
		raw, _ := json.Marshal(envMap)
		send(fakeOutbound{Type: "text_delta", Delta: string(raw)})
		send(fakeOutbound{Type: "turn_terminal", Status: "completed", Disposition: "reusable", ProviderSessionID: providerSessID})

	case strings.HasPrefix(prompt, "SCENARIO:HOST_TOOL:"):
		toolName := strings.TrimPrefix(prompt, "SCENARIO:HOST_TOOL:")
		respText, err := callLoopbackMCP(toolName, map[string]any{"echo": "from-fake-cli"})
		if err != nil {
			send(fakeOutbound{Type: "text_delta", Delta: "mcp_err:" + err.Error()})
		} else {
			send(fakeOutbound{Type: "text_delta", Delta: "mcp_ok:" + respText})
		}
		send(fakeOutbound{Type: "turn_terminal", Status: "completed", Disposition: "reusable", ProviderSessionID: providerSessID})

	case strings.HasPrefix(prompt, "SCENARIO:HITL"):
		reqID := "req-hitl-1"
		ch := make(chan fakeInbound, 1)
		mu.Lock()
		decisionChs[reqID] = ch
		mu.Unlock()

		send(fakeOutbound{
			Type:      "decision_requested",
			RequestID: reqID,
			Kind:      "permission",
			ToolName:  "shell",
			Title:     "Run shell command",
		})
		resp := <-ch
		send(fakeOutbound{Type: "text_delta", Delta: "decision=" + resp.Outcome + ":" + resp.Message})
		send(fakeOutbound{Type: "turn_terminal", Status: "completed", Disposition: "reusable", ProviderSessionID: providerSessID})

	case strings.HasPrefix(prompt, "SCENARIO:SOFT_CANCEL"):
		send(fakeOutbound{Type: "text_delta", Delta: "working..."})
		<-softCancel
		send(fakeOutbound{Type: "text_delta", Delta: "interrupted_cleanly"})
		send(fakeOutbound{Type: "turn_terminal", Status: "interrupted", Disposition: "reusable", ProviderSessionID: providerSessID})

	case strings.HasPrefix(prompt, "SCENARIO:HARD_CANCEL_GRANDCHILD"):
		// Spawn a sleeping grandchild in the same process group and emit its PID.
		gc := exec.Command("sh", "-c", "sleep 60")
		if err := gc.Start(); err == nil {
			send(fakeOutbound{Type: "grandchild_spawned", GrandchildPID: gc.Process.Pid})
		}
		send(fakeOutbound{Type: "tool_started", CallID: "tool-long", ToolName: "bash"})
		// Wait forever until hard killed.
		select {}

	case strings.HasPrefix(prompt, "SCENARIO:STEER"):
		send(fakeOutbound{Type: "text_delta", Delta: "started;"})
		st := <-steerCh
		send(fakeOutbound{Type: "text_delta", Delta: "steered:" + st.Priority + ":" + st.Prompt})
		send(fakeOutbound{Type: "turn_terminal", Status: "completed", Disposition: "reusable", ProviderSessionID: providerSessID})

	case strings.HasPrefix(prompt, "SCENARIO:CRASH_MID_TOOL"):
		send(fakeOutbound{Type: "tool_started", CallID: "tool-crash-1", ToolName: "edit_file"})
		send(fakeOutbound{Type: "subagent_started", SubagentID: "sub-crash-1", Message: "researcher"})
		send(fakeOutbound{Type: "decision_requested", RequestID: "dec-crash-1", Kind: "permission", ToolName: "bash"})
		fmt.Fprintln(os.Stderr, "fatal crash with leaked token=sk-secret-crash-1234567890")
		os.Exit(1)

	case strings.HasPrefix(prompt, "SCENARIO:FAIL_AUTH"):
		fmt.Fprintln(os.Stderr, "HTTP 401 Unauthorized: Authorization: Bearer sk-secret-401-abcdef123456")
		send(fakeOutbound{
			Type:        "turn_terminal",
			Status:      "failed",
			Disposition: "broken",
			FailureKind: "auth",
			Code:        "401",
			Message:     "authentication failed with token sk-secret-401-abcdef123456",
		})

	case strings.HasPrefix(prompt, "SCENARIO:FAIL_RATE_LIMIT"):
		resetAt := time.Date(2026, 12, 7, 13, 0, 0, 0, time.UTC).Format(time.RFC3339)
		send(fakeOutbound{
			Type:              "turn_terminal",
			Status:            "failed",
			Disposition:       "reusable",
			FailureKind:       "rate_limit",
			Code:              "429",
			Message:           "rate limit exceeded",
			ResetAt:           resetAt,
			ProviderSessionID: providerSessID,
		})

	case strings.HasPrefix(prompt, "SCENARIO:BG_START"):
		send(fakeOutbound{Type: "bg_work", ActiveBG: 1, Message: "background indexer running"})
		send(fakeOutbound{Type: "text_delta", Delta: "bg_started"})
		send(fakeOutbound{Type: "turn_terminal", Status: "completed", Disposition: "reusable", ProviderSessionID: providerSessID})

	case strings.HasPrefix(prompt, "SCENARIO:BG_STOP"):
		send(fakeOutbound{Type: "bg_work", ActiveBG: 0, Message: "background indexer done"})
		send(fakeOutbound{Type: "text_delta", Delta: "bg_stopped"})
		send(fakeOutbound{Type: "turn_terminal", Status: "completed", Disposition: "reusable", ProviderSessionID: providerSessID})

	default:
		send(fakeOutbound{Type: "reasoning_delta", Delta: "analyzing " + prompt})
		send(fakeOutbound{Type: "text_delta", Delta: "echo:" + prompt + "|model=" + model + "|perm=" + permMode + "|pid=" + strconv.Itoa(pid)})
		send(fakeOutbound{Type: "turn_terminal", Status: "completed", Disposition: "reusable", ProviderSessionID: providerSessID})
	}
}

type fakeMCPConfig struct {
	Servers []struct {
		Name    string            `json:"name"`
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers"`
	} `json:"servers"`
}

func callLoopbackMCP(toolName string, args map[string]any) (string, error) {
	profDir := os.Getenv(EnvFakeProfileDir)
	raw, err := os.ReadFile(filepath.Join(profDir, "mcp.json"))
	if err != nil {
		return "", fmt.Errorf("read mcp.json: %w", err)
	}
	var cfg fakeMCPConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return "", err
	}
	if len(cfg.Servers) == 0 {
		return "", fmt.Errorf("no mcp servers configured")
	}
	srv := cfg.Servers[0]

	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      toolName,
			"arguments": args,
		},
	})
	req, err := http.NewRequest(http.MethodPost, srv.URL, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range srv.Headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	respBytes, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("http %d: %s", resp.StatusCode, string(respBytes))
	}
	return string(respBytes), nil
}
