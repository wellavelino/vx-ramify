package run

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Local runs commands via os/exec.
type Local struct{}

const stderrTailMax = 8 << 10

func (Local) Run(ctx context.Context, c Cmd) error {
	cmd, tail := buildCmd(ctx, c)
	return wrap(ctx, c, cmd.Run(), tail)
}

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func buildCmd(ctx context.Context, c Cmd) (*exec.Cmd, *Tail) {
	cmd := exec.CommandContext(ctx, c.Name, c.Args...)
	cmd.Dir = c.Dir
	cmd.Env = c.Env
	cmd.Stdin = c.Stdin
	stdout, stderr := c.Stdout, c.Stderr
	// When stdout and stderr target the same non-nil writer, wrap it because
	// cmd.Stderr is wrapped in io.MultiWriter (making cmd.Stdout != cmd.Stderr)
	// so os/exec copies the two pipes concurrently from separate goroutines.
	if stdout != nil && stderr != nil && stdout == stderr {
		sw := &syncWriter{w: stdout}
		stdout, stderr = sw, sw
	}
	cmd.Stdout = stdout
	tail := NewTail(stderrTailMax)
	if stderr != nil {
		cmd.Stderr = io.MultiWriter(stderr, tail)
	} else {
		cmd.Stderr = tail
	}
	if c.OwnGroup {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error {
			if cmd.Process == nil {
				return nil
			}
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		cmd.WaitDelay = 2 * time.Second
	}
	return cmd, tail
}

func wrap(ctx context.Context, c Cmd, err error, t *Tail) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return &CanceledError{Cmd: c.Name, Err: ctx.Err(), Stderr: t.String()}
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return &ExitError{Cmd: c.String(), Code: ee.ExitCode(), Stderr: t.String()}
	}
	return fmt.Errorf("%s: %w", c.Name, err)
}

// Tail keeps the last max bytes written to it on whole-line boundaries.
type Tail struct {
	mu     sync.Mutex
	max    int
	b      []byte
	cut    bool
	atLine bool
}

// CutMarker prefixes a Tail that dropped earlier bytes.
const CutMarker = "(earlier output omitted)"

// NewTail returns a Tail retaining at most max bytes.
func NewTail(max int) *Tail { return &Tail{max: max} }

func (t *Tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if over := len(t.b) - t.max; over > 0 {
		t.atLine = t.b[over-1] == '\n'
		t.b = append(t.b[:0], t.b[over:]...)
		t.cut = true
	}
	return len(p), nil
}

// String returns the retained tail, starting at the first whole line under
// CutMarker if any bytes were dropped.
func (t *Tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.cut {
		return string(t.b)
	}
	rest := string(t.b)
	if !t.atLine {
		_, rest, _ = strings.Cut(rest, "\n")
	}
	return CutMarker + "\n" + rest
}
