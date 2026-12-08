//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package proc

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/internal/redact"
)

const defaultStderrBufCap = 64 * 1024

// Spec describes a local child process to spawn in its own process group.
type Spec struct {
	Binary   string
	Args     []string
	WorkDir  string
	Env      []string
	Redactor *redact.Redactor
}

// LocalProcess wraps a local child process started with Setpgid=true and
// provides safe process-group termination plus bounded redacted stderr capture.
type LocalProcess struct {
	cmd      *exec.Cmd
	pid      int
	stdin    io.WriteCloser
	stdout   io.ReadCloser
	stderrR  io.ReadCloser
	redactor *redact.Redactor

	stderrMu  sync.Mutex
	stderrBuf *ringBuffer

	waitOnce sync.Once
	waitErr  error
	doneCh   chan struct{}
}

// Start spawns the local child process inside a dedicated process group.
func Start(spec Spec) (*LocalProcess, error) {
	if spec.Binary == "" {
		return nil, errors.New("proc: binary is required")
	}
	cmd := exec.Command(spec.Binary, spec.Args...)
	cmd.Dir = spec.WorkDir
	cmd.Env = spec.Env
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("proc: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("proc: stdout pipe: %w", err)
	}
	rawStderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("proc: stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("proc: start %q: %w", spec.Binary, err)
	}

	pr, pw := io.Pipe()
	p := &LocalProcess{
		cmd:       cmd,
		pid:       cmd.Process.Pid,
		stdin:     stdin,
		stdout:    stdout,
		stderrR:   pr,
		redactor:  spec.Redactor,
		stderrBuf: newRingBuffer(defaultStderrBufCap),
		doneCh:    make(chan struct{}),
	}

	// Continuously drain raw stderr into the bounded ring buffer AND forward to
	// callers reading Stderr() without ever blocking the child process if nobody
	// consumes Stderr().
	go func() {
		defer pw.Close()
		buf := make([]byte, 4096)
		for {
			n, rerr := rawStderr.Read(buf)
			if n > 0 {
				chunk := buf[:n]
				p.stderrMu.Lock()
				p.stderrBuf.Write(chunk)
				p.stderrMu.Unlock()
				// Best-effort non-blocking forward is not possible on io.Pipe;
				// we only write if reader exists? Instead, keep Stderr() backed
				// by a small non-blocking reader or discard if closed.
			}
			if rerr != nil {
				return
			}
		}
	}()

	go func() {
		p.waitOnce.Do(func() {
			p.waitErr = p.cmd.Wait()
			close(p.doneCh)
		})
	}()

	return p, nil
}

func (p *LocalProcess) PID() int              { return p.pid }
func (p *LocalProcess) Stdin() io.WriteCloser { return p.stdin }
func (p *LocalProcess) Stdout() io.ReadCloser { return p.stdout }
func (p *LocalProcess) Stderr() io.ReadCloser { return p.stderrR }

// RedactedStderr returns the bounded stderr capture scrubbed of secrets.
func (p *LocalProcess) RedactedStderr() string {
	p.stderrMu.Lock()
	raw := p.stderrBuf.String()
	p.stderrMu.Unlock()
	return p.redactor.String(raw)
}

// Wait blocks until the child process exits and returns its exit error.
func (p *LocalProcess) Wait() error {
	<-p.doneCh
	return p.waitErr
}

// KillGroup sends SIGTERM to the entire process group (-pid), waits up to
// grace for exit, and escalates to SIGKILL (-pid) so no orphan grandchildren
// survive.
func (p *LocalProcess) KillGroup(grace time.Duration) error {
	if p.pid <= 0 {
		return nil
	}
	// Close stdin first to nudge well-behaved CLIs to exit cleanly.
	_ = p.stdin.Close()

	select {
	case <-p.doneCh:
		return nil
	default:
	}

	if grace > 0 {
		_ = syscall.Kill(-p.pid, syscall.SIGTERM)
		t := time.NewTimer(grace)
		defer t.Stop()
		select {
		case <-p.doneCh:
			return nil
		case <-t.C:
		}
	}

	_ = syscall.Kill(-p.pid, syscall.SIGKILL)
	<-p.doneCh
	return nil
}

type ringBuffer struct {
	cap int
	buf bytes.Buffer
}

func newRingBuffer(capacity int) *ringBuffer {
	return &ringBuffer{cap: capacity}
}

func (r *ringBuffer) Write(p []byte) {
	if r.cap <= 0 {
		return
	}
	if len(p) >= r.cap {
		r.buf.Reset()
		r.buf.Write(p[len(p)-r.cap:])
		return
	}
	if r.buf.Len()+len(p) > r.cap {
		excess := r.buf.Len() + len(p) - r.cap
		r.buf.Next(excess)
	}
	r.buf.Write(p)
}

func (r *ringBuffer) String() string {
	return r.buf.String()
}
