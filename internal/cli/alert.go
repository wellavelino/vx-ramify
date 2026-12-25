package cli

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"

	"github.com/spf13/cobra"

	"github.com/wellavelino/vx-ramify/internal/alert"
	"github.com/wellavelino/vx-ramify/internal/errs"
	"github.com/wellavelino/vx-ramify/internal/fork"
	"github.com/wellavelino/vx-ramify/internal/run"
)

func (a *app) onAlertCmd() *cobra.Command {
	var (
		sel       fork.ForkSelector
		listen    string
		tokenFile string
	)
	cmd := &cobra.Command{
		Use:   "on-alert <copy>... (--machine ... | --network ... | --label ...) --token-file <file> [-- <command...>]",
		Short: "Listen for Prometheus Alertmanager webhooks, fork the stuck system immediately, and run a handler",
		RunE: func(cmd *cobra.Command, args []string) error {
			var then []string
			if dash := cmd.ArgsLenAtDash(); dash >= 0 {
				args, then = args[:dash], args[dash:]
				if len(then) == 0 {
					return errs.Refusedf("no command specified after --")
				}
			}
			if len(args) == 0 {
				return errs.Refusedf("specify one or more copy names to create when an alert fires")
			}
			if tokenFile == "" {
				return errs.Refusedf("--token-file is required")
			}
			if err := alert.CheckAddress(listen); err != nil {
				return err
			}
			token, err := alert.ReadToken(tokenFile)
			if err != nil {
				return err
			}
			if len(then) > 0 {
				if _, err := exec.LookPath(then[0]); err != nil {
					return errs.Refusedf("handler after --: %v", err)
				}
			}

			// Protect against SIGPIPE killing vx-ramify while production VMs are paused!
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
			if err := fork.ValidateCopyNames(roles, args); err != nil {
				return err
			}

			l, err := net.Listen("tcp", listen)
			if err != nil {
				return errs.Preflightf("listen %s: %v", listen, err)
			}
			defer l.Close()

			logf := func(format string, v ...any) {
				fmt.Fprintln(a.stderr, "vx-ramify: "+escapeControl(fmt.Sprintf(format, v...)))
			}
			logf("listening for alerts on http://%s/alert (copies: %s)", l.Addr().String(), strings.Join(args, ", "))

			srv := &alert.Server{
				Token: token,
				Now:   a.now,
				Logf:  logf,
				Held: func() (string, error) {
					held, err := m.Held(args)
					if err != nil || len(held) == 0 {
						return "", err
					}
					return "copies already exist (" + strings.Join(held, ", ") + "); destroy them to accept the next alert", nil
				},
				Fork: func(ctx context.Context) (any, error) {
					return m.Fork(ctx, sel, args)
				},
			}
			if len(then) > 0 {
				srv.Then = func(ctx context.Context, res any) error {
					fr := res.(*fork.ForkResult)
					env := append(os.Environ(),
						"RAMIFY_COPIES="+strings.Join(args, " "),
						"RAMIFY_TAKEN_AT="+fr.TakenAt.UTC().Format("2006-01-02T15:04:05.999999999Z"),
					)
					return a.runner.Run(ctx, run.Cmd{
						Name:     then[0],
						Args:     then[1:],
						Env:      env,
						Stdout:   tolerant{a.stdout},
						Stderr:   a.stderr,
						OwnGroup: true,
					})
				}
			}
			return srv.Run(cmd.Context(), l)
		},
	}
	bindSelectorFlags(cmd, &sel)
	cmd.Flags().StringVar(&listen, "listen", "127.0.0.1:9099", "Private/loopback <ip>:<port> for POST/GET /alert")
	cmd.Flags().StringVar(&tokenFile, "token-file", "", "Path to mode-0600 file containing bearer token")
	return cmd
}
