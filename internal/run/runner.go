// Package run executes local subprocesses (primarily the Virtax CLI, vx,
// and user-supplied referee checks).
package run

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
)

// Cmd describes one process invocation. A nil Env inherits the parent environment.
type Cmd struct {
	Name   string
	Args   []string
	Dir    string
	Env    []string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	// OwnGroup puts the child in its own process group so a terminal Ctrl-C
	// does not interrupt cleanup commands: only a canceled context ends it.
	OwnGroup bool
}

// Argv returns Name followed by Args.
func (c Cmd) Argv() []string { return append([]string{c.Name}, c.Args...) }

// String renders the argv for diagnostic messages.
func (c Cmd) String() string { return strings.Join(c.Argv(), " ") }

// Runner runs subprocesses.
type Runner interface {
	// Run runs c; a non-zero exit is returned as *ExitError.
	Run(ctx context.Context, c Cmd) error
}

// ExitError reports a process that exited non-zero.
type ExitError struct {
	Cmd    string
	Code   int
	Stderr string // tail of the process's stderr
	Guest  bool   // true when the command ran inside a Virtax VM
}

// ErrorLines caps the stderr lines included in ExitError.Error().
const ErrorLines = 15

func (e *ExitError) Error() string {
	base := fmt.Sprintf("%s: exit %d", e.Cmd, e.Code)
	if e.Guest || strings.TrimSpace(e.Stderr) == "" {
		return base
	}
	lines := strings.Split(strings.TrimRight(e.Stderr, "\n"), "\n")
	if len(lines) > ErrorLines {
		lines = append([]string{CutMarker}, lines[len(lines)-ErrorLines:]...)
	}
	return base + "\n" + strings.Join(lines, "\n")
}

// CanceledError reports a process ended by context cancellation or deadline.
type CanceledError struct {
	Cmd    string
	Err    error
	Stderr string
	Guest  bool
}

func (e *CanceledError) Error() string {
	return fmt.Sprintf("%s: %v", e.Cmd, e.Err)
}

func (e *CanceledError) Unwrap() error { return e.Err }

// MarkGuest marks any *ExitError or *CanceledError in err as guest-originated.
func MarkGuest(err error) error {
	if err == nil {
		return nil
	}
	var ee *ExitError
	if errors.As(err, &ee) {
		ee.Guest = true
	}
	var ce *CanceledError
	if errors.As(err, &ce) {
		ce.Guest = true
	}
	return err
}
