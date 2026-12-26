package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/wellavelino/vx-ramify/internal/errs"
	"github.com/wellavelino/vx-ramify/internal/fork"
	"github.com/wellavelino/vx-ramify/internal/run"
)

func (a *app) forkCmd() *cobra.Command {
	var sel fork.ForkSelector
	cmd := &cobra.Command{
		Use:   "fork <copy>... (--machine <name|id>... | --network <net> | --label <k=v>)",
		Short: "Snapshot running Virtax VMs together into isolated copies with live TCP preserved",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			res, err := a.manager().Fork(cmd.Context(), sel, args)
			if err != nil {
				return err
			}
			if a.asJSON {
				return a.writeJSON(res)
			}
			a.printForkResult(res)
			return nil
		},
	}
	bindSelectorFlags(cmd, &sel)
	return cmd
}

func (a *app) branchCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "branch <from-copy> <new-copy>...",
		Short: "Fork an existing running copy into child copies with ZERO pause on production",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			res, err := a.manager().Branch(cmd.Context(), args[0], args[1:])
			if err != nil {
				return err
			}
			if a.asJSON {
				return a.writeJSON(res)
			}
			a.printForkResult(res)
			return nil
		},
	}
}

func (a *app) printForkResult(res *fork.ForkResult) {
	total := float64(res.Timings["total"]) / 1000.0
	if res.Parent != "" {
		fmt.Fprintf(a.stdout, "branched from %s in %.2f s (zero pause on production)\n", res.Parent, total)
	} else {
		var maxPause int64
		for _, ms := range res.PausedMs {
			if ms > maxPause {
				maxPause = ms
			}
		}
		fmt.Fprintf(a.stdout, "forked in %.2f s (originals paused %.2f s)\n", total, float64(maxPause)/1000.0)
	}
	for _, cp := range res.Copies {
		fmt.Fprintf(a.stdout, "  %s: %d machines (%s), %d open TCP connections kept\n",
			cp.Name, len(cp.Machines), strings.Join(res.Roles, ", "), cp.Connections)
	}
}

func (a *app) listCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List all active copies and their lineage",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			copies, err := a.manager().List()
			if err != nil {
				return err
			}
			if a.asJSON {
				return a.writeJSON(copies)
			}
			if len(copies) == 0 {
				fmt.Fprintln(a.stdout, "no copies")
				return nil
			}
			tw := tabwriter.NewWriter(a.stdout, 0, 2, 2, ' ', 0)
			fmt.Fprintln(tw, "COPY\tPARENT\tMACHINES\tKEPT TCP\tLEDGER\tREADY")
			for _, cp := range copies {
				parent := cp.Parent
				if parent == "" {
					parent = "(originals)"
				}
				var roles []string
				for _, m := range cp.Machines {
					roles = append(roles, m.Role)
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%v\n",
					cp.Name, parent, strings.Join(roles, ","), cp.Connections, len(cp.Ledger), cp.Ready)
			}
			return tw.Flush()
		},
	}
}

func (a *app) showCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show <copy>",
		Short: "Show metadata, machine IDs, IPs, and recorded command ledger of a copy",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			cp, err := a.manager().Show(args[0])
			if err != nil {
				return err
			}
			if a.asJSON {
				return a.writeJSON(cp)
			}
			fmt.Fprintf(a.stdout, "copy:        %s\n", cp.Name)
			if cp.Parent != "" {
				fmt.Fprintf(a.stdout, "parent:      %s\n", cp.Parent)
			}
			fmt.Fprintf(a.stdout, "network:     %s\n", cp.Network)
			fmt.Fprintf(a.stdout, "taken_at:    %s\n", cp.TakenAt.Format("2006-01-02T15:04:05Z"))
			fmt.Fprintf(a.stdout, "connections: %d kept\n", cp.Connections)
			fmt.Fprintf(a.stdout, "ready:       %v\n", cp.Ready)
			fmt.Fprintln(a.stdout, "machines:")
			for _, m := range cp.Machines {
				fmt.Fprintf(a.stdout, "  %-12s %s (%s)\n", escapeControl(m.Role), escapeControl(m.Instance), escapeControl(m.Address))
			}
			if len(cp.Ledger) > 0 {
				fmt.Fprintln(a.stdout, "ledger:")
				for _, e := range cp.Ledger {
					fmt.Fprintf(a.stdout, "  #%d [%s] (exit %d) %s\n", e.Seq, escapeControl(e.Role), e.ExitCode, escapeControl(e.CommandString()))
				}
			}
			return nil
		},
	}
}

func (a *app) execCmd() *cobra.Command {
	var noRecord bool
	cmd := &cobra.Command{
		Use:   "exec <copy> <machine> -- <command...>",
		Short: "Run a command inside one VM of a copy (recorded in the copy's ledger)",
		RunE: func(cmd *cobra.Command, args []string) error {
			dash := cmd.ArgsLenAtDash()
			if dash != 2 || len(args) <= dash {
				return errs.Refusedf("usage: vx-ramify exec <copy> <machine> -- <command...>")
			}
			copyName, role, argv := args[0], args[1], args[dash:]
			m := a.manager()
			var err error
			if noRecord {
				err = m.ExecRaw(cmd.Context(), copyName, role, a.stdin, a.stdout, a.stderr, argv...)
			} else {
				in, readStdin := stdinWarningNeeded(a.stdin)
				err = m.Exec(cmd.Context(), copyName, role, in, a.stdout, a.stderr, argv...)
				if readStdin() {
					fmt.Fprintln(a.stderr, "vx-ramify: warning: stdin bytes are not recorded in the copy ledger (use sh -c '...' for replayable fixes or pass --no-record)")
				}
			}
			var ee *run.ExitError
			if errors.As(err, &ee) {
				code := ee.Code
				if code == 125 {
					code = 1
				}
				return &exitCodeError{code: code}
			}
			return err
		},
	}
	cmd.Flags().BoolVar(&noRecord, "no-record", false, "Do not append this command to the copy's ledger")
	return cmd
}

func (a *app) tunnelCmd() *cobra.Command {
	var listen int
	cmd := &cobra.Command{
		Use:   "tunnel <copy> <machine> <port>",
		Short: "Forward a local TCP port to a machine inside a copy until Ctrl-C",
		Args:  cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			port, err := strconv.Atoi(args[2])
			if err != nil || port < 1 || port > 65535 {
				return errs.Refusedf("invalid port %q", args[2])
			}
			if listen < 0 || listen > 65535 {
				return errs.Refusedf("invalid --listen port %d", listen)
			}
			return a.manager().Tunnel(cmd.Context(), args[0], args[1], port, listen, a.stderr)
		},
	}
	cmd.Flags().IntVar(&listen, "listen", 0, "Local port to listen on (0 picks a free port)")
	return cmd
}

func (a *app) openCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "open <copy>",
		Short: "Enable outbound internet access on a sealed copy",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := a.manager().OpenEgress(cmd.Context(), args[0]); err != nil {
				return err
			}
			if a.asJSON {
				return a.writeJSON(map[string]any{"copy": args[0], "internet": true})
			}
			fmt.Fprintf(a.stdout, "%s: outbound internet access enabled\n", args[0])
			return nil
		},
	}
}

func (a *app) destroyCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "destroy <copy>... --yes",
		Short: "Destroy one or more copies without touching the original machines",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !yes {
				return errs.Refusedf("pass --yes to destroy copies: %s", strings.Join(args, ", "))
			}
			res, err := a.manager().Destroy(cmd.Context(), args)
			if err != nil {
				return err
			}
			if a.asJSON {
				return a.writeJSON(res)
			}
			fmt.Fprintf(a.stdout, "destroyed: %s\n", strings.Join(res.Destroyed, ", "))
			return nil
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "Confirm destruction of the named copies")
	return cmd
}

type countingReader struct {
	r io.Reader
	n atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

func stdinWarningNeeded(r io.Reader) (io.Reader, func() bool) {
	if r == nil {
		return nil, func() bool { return false }
	}
	if f, ok := r.(*os.File); ok {
		st, err := f.Stat()
		if err != nil {
			return f, func() bool { return false }
		}
		if st.Mode().IsRegular() {
			before, serr := f.Seek(0, io.SeekCurrent)
			return f, func() bool {
				if serr == nil {
					if after, err := f.Seek(0, io.SeekCurrent); err == nil {
						return after > before
					}
				}
				return st.Size() > 0
			}
		}
		// Keep TTYs, sockets, and pipes as *os.File so os/exec passes the fd
		// directly without spawning a blocking io.Copy goroutine.
		return f, func() bool { return false }
	}
	cr := &countingReader{r: r}
	return cr, func() bool { return cr.n.Load() > 0 }
}
