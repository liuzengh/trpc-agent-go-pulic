//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package toolgateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	defaultHeartbeatInterval = 15 * time.Second
	defaultReadHeaderTimeout = 10 * time.Second
)

// ToolSpec defines one host-side Go tool registered on a session route.
type ToolSpec struct {
	Name        string
	Description string
	InputSchema json.RawMessage
	Timeout     time.Duration
	Invoke      func(ctx context.Context, args json.RawMessage) (json.RawMessage, error)
}

// ToolObserver receives lifecycle callbacks for host MCP tool invocations so
// the engine can project them into the active Turn's canonical event stream.
type ToolObserver interface {
	OnToolStarted(callID, name string, input json.RawMessage)
	OnToolFinished(callID, name string, output json.RawMessage, errMsg string)
}

// Endpoint describes the loopback MCP HTTP endpoint exposed for one session.
type Endpoint struct {
	RouteID     string
	URL         string
	BearerToken string
	Headers     map[string]string
}

type routeState struct {
	routeID         string
	token           string
	server          *mcp.Server
	longRunningTool map[string]bool

	turnMu       sync.RWMutex
	turnCtx      context.Context
	turnObserver ToolObserver
}

func (r *routeState) setActiveTurn(ctx context.Context, obs ToolObserver) {
	r.turnMu.Lock()
	defer r.turnMu.Unlock()
	r.turnCtx = ctx
	r.turnObserver = obs
}

func (r *routeState) clearActiveTurn() {
	r.turnMu.Lock()
	defer r.turnMu.Unlock()
	r.turnCtx = nil
	r.turnObserver = nil
}

func (r *routeState) activeTurn() (context.Context, ToolObserver) {
	r.turnMu.RLock()
	defer r.turnMu.RUnlock()
	return r.turnCtx, r.turnObserver
}

type routeCtxKey struct{}

// Gateway lazily hosts a single 127.0.0.1:0 loopback MCP HTTP server shared
// across sessions in an Engine, with per-session isolated random routes and
// Bearer token authentication.
type Gateway struct {
	mu                sync.Mutex
	started           bool
	closed            bool
	addr              string
	httpServer        *http.Server
	listener          net.Listener
	routes            map[string]*routeState
	heartbeatInterval time.Duration
	jsonHandler       http.Handler
	sseHandler        http.Handler
}

// New constructs an unstarted (lazy) Loopback MCP Gateway.
func New() *Gateway {
	return &Gateway{
		routes:            make(map[string]*routeState),
		heartbeatInterval: defaultHeartbeatInterval,
	}
}

// SetHeartbeatInterval overrides the SSE progress keepalive cadence for
// Timeout==0 long-running tools (useful in tests).
func (g *Gateway) SetHeartbeatInterval(d time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if d > 0 {
		g.heartbeatInterval = d
	}
}

func (g *Gateway) ensureStartedLocked() error {
	if g.closed {
		return errors.New("toolgateway: gateway closed")
	}
	if g.started {
		return nil
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("toolgateway: listen loopback: %w", err)
	}

	makeProtocol := func(jsonResp bool) http.Handler {
		return mcp.NewStreamableHTTPHandler(
			func(r *http.Request) *mcp.Server {
				rs, _ := r.Context().Value(routeCtxKey{}).(*routeState)
				if rs == nil {
					return nil
				}
				return rs.server
			},
			&mcp.StreamableHTTPOptions{
				Stateless:                    true,
				JSONResponse:                 jsonResp,
				PropagateRequestCancellation: true,
			},
		)
	}

	g.jsonHandler = makeProtocol(true)
	g.sseHandler = makeProtocol(false)
	g.listener = ln
	g.addr = ln.Addr().String()
	// WriteTimeout stays 0 so Timeout==0 long-running tools are never severed.
	g.httpServer = &http.Server{
		Handler:           http.HandlerFunc(g.serveHTTP),
		ReadHeaderTimeout: defaultReadHeaderTimeout,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	g.started = true
	go func() {
		_ = g.httpServer.Serve(ln)
	}()
	return nil
}

// Register creates an isolated per-session MCP route with a random path and
// Bearer token, starting the loopback listener lazily on first registration.
func (g *Gateway) Register(tools []ToolSpec) (*Endpoint, error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if err := g.ensureStartedLocked(); err != nil {
		return nil, err
	}

	routeID, err := randomHex(16)
	if err != nil {
		return nil, err
	}
	token, err := randomHex(24)
	if err != nil {
		return nil, err
	}

	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "cliagent-host-tools",
		Version: "1.0.0",
	}, nil)

	rs := &routeState{
		routeID:         routeID,
		token:           token,
		server:          srv,
		longRunningTool: make(map[string]bool),
	}

	for _, spec := range tools {
		toolSpec := spec
		if toolSpec.Name == "" || toolSpec.Invoke == nil {
			continue
		}
		if toolSpec.Timeout == 0 {
			rs.longRunningTool[toolSpec.Name] = true
		}
		schema := normalizeSchema(toolSpec.InputSchema)
		srv.AddTool(&mcp.Tool{
			Name:        toolSpec.Name,
			Description: toolSpec.Description,
			InputSchema: schema,
		}, g.makeHandler(rs, toolSpec))
	}

	g.routes[routeID] = rs
	endpointURL := fmt.Sprintf("http://%s/mcp/%s", g.addr, routeID)
	return &Endpoint{
		RouteID:     routeID,
		URL:         endpointURL,
		BearerToken: token,
		Headers: map[string]string{
			"Authorization": "Bearer " + token,
		},
	}, nil
}

// BindTurn binds the currently executing Turn context and event observer to a
// session route so tool calls inherit turn cancellation and emit canonical events.
func (g *Gateway) BindTurn(routeID string, turnCtx context.Context, obs ToolObserver) {
	g.mu.Lock()
	rs := g.routes[routeID]
	g.mu.Unlock()
	if rs != nil {
		rs.setActiveTurn(turnCtx, obs)
	}
}

// UnbindTurn detaches the active Turn from a session route.
func (g *Gateway) UnbindTurn(routeID string) {
	g.mu.Lock()
	rs := g.routes[routeID]
	g.mu.Unlock()
	if rs != nil {
		rs.clearActiveTurn()
	}
}

// Revoke immediately invalidates a session's route and Bearer token.
func (g *Gateway) Revoke(routeID string) {
	g.mu.Lock()
	rs := g.routes[routeID]
	delete(g.routes, routeID)
	g.mu.Unlock()
	if rs != nil {
		rs.clearActiveTurn()
	}
}

// Close gracefully shuts down the loopback HTTP server if it was started.
func (g *Gateway) Close(ctx context.Context) error {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return nil
	}
	g.closed = true
	srv := g.httpServer
	g.routes = make(map[string]*routeState)
	g.mu.Unlock()

	if srv != nil {
		return srv.Shutdown(ctx)
	}
	return nil
}

func (g *Gateway) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.URL.Path, "/mcp/") {
		http.NotFound(w, r)
		return
	}
	routeID := strings.TrimPrefix(r.URL.Path, "/mcp/")
	if idx := strings.IndexByte(routeID, '/'); idx >= 0 {
		routeID = routeID[:idx]
	}

	g.mu.Lock()
	rs := g.routes[routeID]
	jsonHandler := g.jsonHandler
	sseHandler := g.sseHandler
	g.mu.Unlock()

	if rs == nil {
		http.NotFound(w, r)
		return
	}

	authHeader := r.Header.Get("Authorization")
	expected := "Bearer " + rs.token
	if subtle.ConstantTimeCompare([]byte(authHeader), []byte(expected)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	useSSE := false
	if r.Method == http.MethodPost && r.Body != nil {
		bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 4*1024*1024))
		if err == nil {
			r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
			if isLongRunningToolCall(bodyBytes, rs.longRunningTool) && strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
				useSSE = true
			}
		}
	}

	ctx := context.WithValue(r.Context(), routeCtxKey{}, rs)
	r = r.WithContext(ctx)

	if useSSE {
		sseHandler.ServeHTTP(w, r)
		return
	}
	jsonHandler.ServeHTTP(w, r)
}

func (g *Gateway) makeHandler(rs *routeState, spec ToolSpec) mcp.ToolHandler {
	return func(reqCtx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var rawArgs json.RawMessage
		if req != nil && req.Params != nil && len(req.Params.Arguments) > 0 {
			rawArgs = append(json.RawMessage(nil), req.Params.Arguments...)
		} else {
			rawArgs = json.RawMessage(`{}`)
		}

		turnCtx, obs := rs.activeTurn()
		invokeCtx, cancel := mergeCancelContexts(reqCtx, turnCtx)
		defer cancel()

		if spec.Timeout > 0 {
			var timeoutCancel context.CancelFunc
			invokeCtx, timeoutCancel = context.WithTimeout(invokeCtx, spec.Timeout)
			defer timeoutCancel()
		}

		// Long-running tools (Timeout == 0): emit periodic MCP progress
		// keepalive notifications over SSE so HTTP intermediaries / CLI clients
		// do not time out an idle connection while waiting.
		stopHeartbeat := func() {}
		if spec.Timeout == 0 && req != nil && req.Session != nil {
			g.mu.Lock()
			interval := g.heartbeatInterval
			g.mu.Unlock()
			hbDone := make(chan struct{})
			stopHeartbeat = func() { close(hbDone) }
			go func() {
				ticker := time.NewTicker(interval)
				defer ticker.Stop()
				var step float64
				for {
					select {
					case <-hbDone:
						return
					case <-invokeCtx.Done():
						return
					case <-ticker.C:
						step++
						_ = req.Session.NotifyProgress(invokeCtx, &mcp.ProgressNotificationParams{
							ProgressToken: "heartbeat-" + spec.Name,
							Progress:      step,
							Message:       "running",
						})
					}
				}
			}()
		}
		defer stopHeartbeat()

		callID := "host-" + uuid.NewString()
		if obs != nil {
			obs.OnToolStarted(callID, spec.Name, rawArgs)
		}

		out, err := invokeWithRecover(invokeCtx, spec.Invoke, rawArgs)
		if err != nil {
			if obs != nil {
				obs.OnToolFinished(callID, spec.Name, nil, err.Error())
			}
			return &mcp.CallToolResult{
				IsError: true,
				Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}},
			}, nil
		}

		if obs != nil {
			obs.OnToolFinished(callID, spec.Name, out, "")
		}

		text := string(out)
		if text == "" {
			text = "{}"
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: text}},
		}, nil
	}
}

func invokeWithRecover(ctx context.Context, fn func(context.Context, json.RawMessage) (json.RawMessage, error), args json.RawMessage) (out json.RawMessage, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("host tool panic: %v", r)
		}
	}()
	return fn(ctx, args)
}

func mergeCancelContexts(parent, extra context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	if extra == nil {
		return ctx, cancel
	}
	stop := context.AfterFunc(extra, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

func normalizeSchema(raw json.RawMessage) any {
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		}
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		}
	}
	if _, ok := m["type"]; !ok {
		m["type"] = "object"
	}
	return m
}

func isLongRunningToolCall(body []byte, longTools map[string]bool) bool {
	if len(longTools) == 0 {
		return false
	}
	var env struct {
		Method string `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return false
	}
	return env.Method == "tools/call" && longTools[env.Params.Name]
}

func randomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
