package qemu

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"sync"
)

// Process is a handle to a long-running background process (a VM).
type Process interface {
	PID() int
	// Wait blocks until the process exits. Call it exactly once.
	Wait() error
	Kill() error
}

// Runner abstracts process execution so the backend can be tested with a mock.
type Runner interface {
	// Output runs a command to completion and returns stdout+stderr.
	Output(ctx context.Context, name string, args ...string) ([]byte, error)
	// Start launches a background process that outlives any request context.
	Start(name string, args ...string) (Process, error)
}

// ExecRunner is the production Runner. It never goes through a shell, so
// arguments cannot be re-interpreted (command injection).
type ExecRunner struct{}

// Output implements Runner.
func (ExecRunner) Output(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	hideWindow(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("run %s %s: %w: %s", name, strings.Join(args, " "), err, tail(out, 512))
	}
	return out, nil
}

// Start implements Runner.
func (ExecRunner) Start(name string, args ...string) (Process, error) {
	// Deliberately exec.Command, not CommandContext: the VM must keep running
	// after the request that started it is done.
	cmd := exec.Command(name, args...)
	noConsole(cmd)
	buf := &tailBuffer{max: 4096}
	// Keep QEMU's stderr tail so a failed launch can be explained to the user.
	cmd.Stderr = buf
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", name, err)
	}
	return &execProcess{cmd: cmd, stderr: buf}, nil
}

type execProcess struct {
	cmd    *exec.Cmd
	stderr *tailBuffer
}

func (p *execProcess) PID() int { return p.cmd.Process.Pid }

func (p *execProcess) Kill() error { return p.cmd.Process.Kill() }

func (p *execProcess) Wait() error {
	if err := p.cmd.Wait(); err != nil {
		if msg := strings.TrimSpace(p.stderr.String()); msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}

// tailBuffer keeps only the last max bytes written to it.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(bytes.ToValidUTF8(t.buf, nil))
}

func tail(b []byte, n int) string {
	s := strings.TrimSpace(string(b))
	if len(s) > n {
		s = s[len(s)-n:]
	}
	return s
}
