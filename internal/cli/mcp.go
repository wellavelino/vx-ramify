package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"

	"github.com/wellavelino/vx-ramify/internal/agent"
	"github.com/wellavelino/vx-ramify/internal/errs"
	"github.com/wellavelino/vx-ramify/internal/fork"
	"github.com/wellavelino/vx-ramify/internal/run"
)

func (a *app) mcpCmd() *cobra.Command {
	var (
		sel         fork.ForkSelector
		prefix      string
		maxCopies   int
		keep        bool
		serialCheck bool
		inner       bool
	)
	cmd := &cobra.Command{
		Use:   "mcp (--machine ... | --network ... | --label ...) [-- <check-cmd...>]",
		Short: "Serve an MCP server over stdio letting AI agents fork, branch, diff, verify, and extract fixes",
		RunE: func(cmd *cobra.Command, args []string) error {
			var check []string
			if dash := cmd.ArgsLenAtDash(); dash >= 0 {
				args, check = args[:dash], args[dash:]
				if len(check) == 0 {
					return errs.Refusedf("no check command specified after --")
				}
			}
			if len(args) > 0 {
				return errs.Refusedf("unexpected argument %q (place check command after --)", args[0])
			}
			if a.asJSON {
				return errs.Refusedf("mcp speaks JSON-RPC over stdio; omit --json")
			}
			if maxCopies < 1 || maxCopies > 20 {
				return errs.Refusedf("--max must be between 1 and 20")
			}
			if err := fork.ValidName(prefix); err != nil {
				return errs.Refusedf("--prefix: %v", err)
			}
			if len(check) > 0 {
				if _, err := exec.LookPath(check[0]); err != nil {
					return errs.Refusedf("check command after --: %v", err)
				}
			}
			if !inner {
				return a.inOwnSession(cmd.Context())
			}

			ignoreClosedPipes()
			a.stderr = tolerant{a.stderr}

			m := a.manager()
			chosen, err := m.ResolveSelector(cmd.Context(), sel)
			if err != nil {
				return err
			}
			roles := make([]string, len(chosen))
			for i, vm := range chosen {
				roles[i] = vm.Role()
			}

			s := &agent.Server{
				Version:     Version,
				Roles:       roles,
				Prefix:      prefix,
				Max:         maxCopies,
				Keep:        keep,
				SerialCheck: serialCheck,
				Now:         a.now,
				Logf: func(format string, v ...any) {
					fmt.Fprintln(a.stderr, "vx-ramify: "+escapeControl(fmt.Sprintf(format, v...)))
				},
				Find: m.ID,
				Fork: func(ctx context.Context, names []string) (time.Time, map[string]string, error) {
					res, ferr := m.Fork(ctx, sel, names)
					return unpackForkIDs(res, ferr)
				},
				Branch: func(ctx context.Context, from string, names []string) (time.Time, map[string]string, error) {
					res, berr := m.Branch(ctx, from, names)
					return unpackForkIDs(res, berr)
				},
				Exec: func(ctx context.Context, copyName, role string, out io.Writer, argv ...string) (int, error) {
					eerr := m.Exec(ctx, copyName, role, nil, out, out, argv...)
					if eerr == nil {
						return 0, nil
					}
					var ee *run.ExitError
					if errors.As(eerr, &ee) && ee.Code != 125 {
						return ee.Code, nil
					}
					return 0, eerr
				},
				Diff: m.Diff,
				Destroy: func(ctx context.Context, name string) error {
					_, derr := m.Destroy(ctx, []string{name})
					return derr
				},
			}
			if len(check) > 0 {
				s.Check = func(ctx context.Context, copyName string, takenAt time.Time, out io.Writer) (int, error) {
					return runExternalCheck(ctx, a.runner, check, copyName, takenAt, out)
				}
				s.ExtractFix = func(ctx context.Context, copyName, baseline string, jobs int) (*fork.ExtractResult, error) {
					return m.ExtractFix(ctx, fork.ExtractOptions{
						Copy:     copyName,
						Baseline: baseline,
						Jobs:     jobs,
						Check: func(ctx context.Context, cand string, takenAt time.Time) (bool, string, error) {
							var buf io.Writer = io.Discard
							code, cerr := runExternalCheck(ctx, a.runner, check, cand, takenAt, buf)
							return code == 0, "", cerr
						},
					})
				}
			}

			return s.Run(cmd.Context(), &mcp.IOTransport{
				Reader: io.NopCloser(a.stdin),
				Writer: nopWriteCloser{a.stdout},
			})
		},
	}
	bindSelectorFlags(cmd, &sel)
	cmd.Flags().StringVar(&prefix, "prefix", "agent", "Prefix for copies created by the agent")
	cmd.Flags().IntVar(&maxCopies, "max", 4, "Maximum copies the agent may hold simultaneously (1..20)")
	cmd.Flags().BoolVar(&keep, "keep", false, "Leave copies running after the agent disconnects")
	cmd.Flags().BoolVar(&serialCheck, "serial-check", false, "Run check calls one at a time (if your check script binds fixed ports)")
	cmd.Flags().BoolVar(&inner, "inner", false, "Internal: already running in isolated session")
	_ = cmd.Flags().MarkHidden("inner")
	return cmd
}

func unpackForkIDs(res *fork.ForkResult, err error) (time.Time, map[string]string, error) {
	ids := map[string]string{}
	var taken time.Time
	if res != nil {
		taken = res.TakenAt
		for _, cp := range res.Copies {
			ids[cp.Name] = cp.ID()
		}
	}
	return taken, ids, err
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

// inOwnSession re-execs mcp in its own session (Setsid) so an abrupt client
// kill/SIGTERM to the client's process group does not leave production VMs paused.
func (a *app) inOwnSession(ctx context.Context) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	args := make([]string, 0, len(os.Args))
	inserted := false
	for _, arg := range os.Args[1:] {
		if !inserted && arg == "--" {
			args = append(args, "--inner")
			inserted = true
		}
		args = append(args, arg)
	}
	if !inserted {
		args = append(args, "--inner")
	}
	c := exec.Command(exe, args...)
	c.Stdin = a.stdin
	c.Stdout = a.stdout
	c.Stderr = a.stderr
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := c.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	var waitErr error
	select {
	case waitErr = <-done:
	case <-ctx.Done():
		_ = c.Process.Signal(syscall.SIGTERM)
		waitErr = <-done
	}
	var ee *exec.ExitError
	if errors.As(waitErr, &ee) {
		return &exitCodeError{code: ee.ExitCode()}
	}
	return waitErr
}
