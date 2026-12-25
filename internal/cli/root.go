// Package cli implements the vx-ramify command-line interface.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/wellavelino/vx-ramify/internal/errs"
	"github.com/wellavelino/vx-ramify/internal/fork"
	"github.com/wellavelino/vx-ramify/internal/run"
	"github.com/wellavelino/vx-ramify/internal/virtax"
)

// Version is set at build time via -ldflags.
var Version = "dev"

type app struct {
	stateDir string
	asJSON   bool
	verbose  bool

	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
	runner run.Runner
	now    func() time.Time
}

// Main runs the CLI with args and returns the process exit code.
func Main(args []string) int {
	a := &app{
		stdin:  os.Stdin,
		stdout: os.Stdout,
		stderr: os.Stderr,
		runner: run.Local{},
		now:    time.Now,
	}
	return a.execute(args)
}

func (a *app) execute(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cmd := a.rootCmd()
	cmd.SetArgs(args)
	cmd.SetIn(a.stdin)
	cmd.SetOut(a.stdout)
	cmd.SetErr(a.stderr)
	err := cmd.ExecuteContext(ctx)
	if err == nil {
		return 0
	}
	var ex *exitCodeError
	if errors.As(err, &ex) {
		return ex.code
	}
	if a.asJSON {
		_ = json.NewEncoder(a.stdout).Encode(map[string]any{
			"code":  string(errs.KindOf(err)),
			"error": err.Error(),
		})
	} else {
		fmt.Fprintf(a.stderr, "vx-ramify: %v\n", err)
	}
	return errs.ExitCode(err)
}

type exitCodeError struct{ code int }

func (e *exitCodeError) Error() string { return fmt.Sprintf("exit %d", e.code) }

func (a *app) rootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:           "vx-ramify",
		Short:         "Branch entire running multi-VM systems on Virtax — RAM, disks, and open TCP connections",
		Version:       Version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.PersistentFlags().StringVar(&a.stateDir, "state-dir", "", "Directory for copy metadata and command ledgers (default: $XDG_STATE_HOME/vx-ramify)")
	root.PersistentFlags().BoolVar(&a.asJSON, "json", false, "Emit machine-readable JSON output")
	root.PersistentFlags().BoolVarP(&a.verbose, "verbose", "v", false, "Stream vx stderr progress output")

	root.AddCommand(
		a.forkCmd(),
		a.branchCmd(),
		a.listCmd(),
		a.showCmd(),
		a.execCmd(),
		a.tunnelCmd(),
		a.openCmd(),
		a.destroyCmd(),
		a.diffCmd(),
		a.extractFixCmd(),
		a.applyCmd(),
		a.onAlertCmd(),
		a.mcpCmd(),
	)
	return root
}

func (a *app) manager() *fork.Manager {
	dir := a.stateDir
	if dir == "" {
		dir = fork.DefaultStateDir()
	}
	var vxLog io.Writer = io.Discard
	if a.verbose {
		vxLog = a.stderr
	}
	return &fork.Manager{
		StateDir: dir,
		Client:   &virtax.Client{Runner: a.runner, Log: vxLog},
		Now:      a.now,
		Logf: func(format string, args ...any) {
			if !a.asJSON {
				fmt.Fprintf(a.stderr, "vx-ramify: %s\n", fmt.Sprintf(format, args...))
			}
		},
	}
}

func (a *app) writeJSON(v any) error {
	enc := json.NewEncoder(a.stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// tolerant swallows write errors so a closed stderr pipe (e.g. disconnected
// MCP client or backgrounded on-alert daemon) never kills vx-ramify while
// production VMs are paused.
type tolerant struct{ w io.Writer }

func (t tolerant) Write(p []byte) (int, error) {
	if t.w != nil {
		_, _ = t.w.Write(p)
	}
	return len(p), nil
}

func ignoreClosedPipes() {
	signal.Ignore(syscall.SIGPIPE)
}

func bindSelectorFlags(cmd *cobra.Command, sel *fork.ForkSelector) {
	cmd.Flags().StringArrayVarP(&sel.Machines, "machine", "m", nil, "Running Virtax machine name or ID to include (repeatable)")
	cmd.Flags().StringVar(&sel.Network, "network", "", "Fork all running Virtax machines on this network ID")
	cmd.Flags().StringVar(&sel.Label, "label", "", "Fork all running Virtax machines matching label key=value")
}

func runExternalCheck(ctx context.Context, r run.Runner, check []string, copyName string, takenAt time.Time, out io.Writer) (int, error) {
	env := append(os.Environ(),
		"RAMIFY_COPY="+copyName,
		"RAMIFY_TAKEN_AT="+takenAt.UTC().Format(time.RFC3339Nano),
	)
	err := r.Run(ctx, run.Cmd{
		Name:     check[0],
		Args:     check[1:],
		Env:      env,
		Stdout:   out,
		Stderr:   out,
		OwnGroup: true,
	})
	if err == nil {
		return 0, nil
	}
	var ee *run.ExitError
	if errors.As(err, &ee) {
		return ee.Code, nil
	}
	return 0, err
}

func escapeControl(s string) string {
	return strings.Map(func(r rune) rune {
		if (r < 0x20 && r != '\t' && r != '\n') || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return '?'
		}
		return r
	}, s)
}
