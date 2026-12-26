package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/wellavelino/vx-ramify/internal/errs"
	"github.com/wellavelino/vx-ramify/internal/fork"
)

func (a *app) diffCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "diff <base-copy> <target-copy>",
		Short: "Diff running processes, open TCP connections, modified files, and command ledger",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			res, err := a.manager().Diff(cmd.Context(), args[0], args[1])
			if err != nil {
				return err
			}
			if a.asJSON {
				return a.writeJSON(res)
			}
			fmt.Fprintf(a.stdout, "diff %s -> %s\n", res.Base, res.Target)
			for _, md := range res.Machines {
				fmt.Fprintf(a.stdout, "\n[%s] open TCP: %d -> %d\n", escapeControl(md.Role), md.BaseConns, md.TargetConns)
				if md.ProbeErrorBase != "" {
					fmt.Fprintf(a.stdout, "  ! base probe error: %s\n", escapeControl(md.ProbeErrorBase))
				}
				if md.ProbeErrorTgt != "" {
					fmt.Fprintf(a.stdout, "  ! target probe error: %s\n", escapeControl(md.ProbeErrorTgt))
				}
				for _, p := range md.StoppedProcs {
					fmt.Fprintf(a.stdout, "  - proc: %s\n", escapeControl(p))
				}
				for _, p := range md.StartedProcs {
					fmt.Fprintf(a.stdout, "  + proc: %s\n", escapeControl(p))
				}
				for _, f := range md.ModifiedFiles {
					fmt.Fprintf(a.stdout, "  ~ file: %s\n", escapeControl(f))
				}
			}
			if len(res.Ledger) > 0 {
				fmt.Fprintf(a.stdout, "\ncommands run in %s (%d):\n", res.Target, len(res.Ledger))
				for _, st := range res.Ledger {
					fmt.Fprintf(a.stdout, "  #%d [%s] (exit %d) %s\n", st.Seq, escapeControl(st.Role), st.ExitCode, escapeControl(st.CommandString()))
				}
			}
			return nil
		},
	}
}

func (a *app) extractFixCmd() *cobra.Command {
	var (
		baseline  string
		scriptOut string
		jsonOut   string
		maxTrials int
		jobs      int
	)
	cmd := &cobra.Command{
		Use:   "extract-fix <copy> [--baseline <base>] -- <check-cmd...>",
		Short: "Delta-debug a repaired copy's command ledger down to the minimal verified fix",
		Long: `Run Zeller's delta-debugging (ddmin) algorithm over the commands recorded in
<copy>'s ledger by branching clean ephemeral copies from <baseline> (zero pause
on production) and testing candidate subsets with the external referee after --.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			dash := cmd.ArgsLenAtDash()
			if dash != 1 || len(args) <= dash {
				return errs.Refusedf("usage: vx-ramify extract-fix <copy> [--baseline <base>] -- <check-cmd...>")
			}
			copyName := args[0]
			check := args[dash:]
			if _, err := exec.LookPath(check[0]); err != nil {
				return errs.Refusedf("check command %q: %v", check[0], err)
			}
			res, err := a.manager().ExtractFix(cmd.Context(), fork.ExtractOptions{
				Copy:      copyName,
				Baseline:  baseline,
				MaxTrials: maxTrials,
				Jobs:      jobs,
				Check: func(ctx context.Context, cand string, takenAt time.Time) (bool, string, error) {
					var out bytes.Buffer
					code, cerr := runExternalCheck(ctx, a.runner, check, cand, takenAt, &out)
					return code == 0, out.String(), cerr
				},
			})
			if err != nil {
				return err
			}
			if scriptOut != "" {
				if err := os.WriteFile(scriptOut, []byte(res.Script), 0o700); err != nil {
					return err
				}
			}
			if jsonOut != "" {
				b, err := json.MarshalIndent(res, "", "  ")
				if err != nil {
					return err
				}
				if err := os.WriteFile(jsonOut, append(b, '\n'), 0o600); err != nil {
					return err
				}
			}
			if a.asJSON {
				return a.writeJSON(res)
			}
			fmt.Fprintf(a.stdout, "extracted minimal fix from %s (baseline %s): %d -> %d step(s) in %d trials\n",
				res.SourceCopy, res.Baseline, res.OriginalSteps, len(res.MinimalSteps), res.Trials)
			for i, st := range res.MinimalSteps {
				fmt.Fprintf(a.stdout, "  %d. [%s] %s\n", i+1, escapeControl(st.Role), escapeControl(st.CommandString()))
			}
			if scriptOut != "" {
				fmt.Fprintf(a.stdout, "wrote verified script to %s\n", scriptOut)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&baseline, "baseline", "", "Untouched baseline copy to branch trials from (defaults to copy's parent)")
	cmd.Flags().StringVar(&scriptOut, "out", "", "Write the verified runnable shell script to this path")
	cmd.Flags().StringVar(&jsonOut, "out-json", "", "Write the full ExtractResult JSON (for `vx-ramify apply --fix-file`) to this path")
	cmd.Flags().IntVar(&maxTrials, "max-trials", 32, "Maximum ephemeral trial branches to run")
	cmd.Flags().IntVar(&jobs, "jobs", 2, "Maximum concurrent ephemeral trial branches per ddmin round")
	return cmd
}

func (a *app) applyCmd() *cobra.Command {
	var (
		fixFile       string
		yes           bool
		includeFailed bool
	)
	cmd := &cobra.Command{
		Use:   "apply [<copy>] [--fix-file <extract.json>] [--yes]",
		Short: "Apply a verified repair to the original production Virtax machines (dry-run by default)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var originals []fork.OriginMachine
			var steps []fork.LedgerEntry
			switch {
			case fixFile != "" && len(args) > 0:
				return errs.Refusedf("pass either <copy> or --fix-file, not both")
			case fixFile != "":
				b, err := os.ReadFile(fixFile)
				if err != nil {
					return errs.Refusedf("read --fix-file: %v", err)
				}
				var ext fork.ExtractResult
				if err := json.Unmarshal(b, &ext); err != nil {
					return errs.Refusedf("parse --fix-file: %v", err)
				}
				if !ext.Verified {
					return errs.Refusedf("--fix-file %s is not marked verified; re-run `vx-ramify extract-fix`", fixFile)
				}
				originals = ext.Originals
				steps = ext.MinimalSteps
			case len(args) == 1:
				cp, err := a.manager().Show(args[0])
				if err != nil {
					return err
				}
				originals = cp.Originals
				steps = cp.Ledger
			default:
				return errs.Refusedf("specify <copy> or --fix-file <extract.json>")
			}

			res, err := a.manager().Apply(cmd.Context(), fork.ApplyOptions{
				Originals:   originals,
				Steps:       steps,
				ApplyNow:    yes,
				AllowFailed: includeFailed || fixFile != "",
			})
			if err != nil {
				return err
			}
			if a.asJSON {
				return a.writeJSON(res)
			}
			if res.DryRun {
				fmt.Fprintln(a.stdout, "dry run (pass --yes to execute against the original Virtax machines):")
			} else {
				fmt.Fprintln(a.stdout, "applied to original Virtax machines:")
			}
			for _, st := range res.Steps {
				fmt.Fprintf(a.stdout, "  %d. [%s -> %s] %s\n", st.Seq, escapeControl(st.Role), escapeControl(st.Instance), escapeControl(strings.Join(st.Argv, " ")))
				if out := strings.TrimSpace(st.Output); out != "" {
					fmt.Fprintf(a.stdout, "     output: %s\n", escapeControl(out))
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&fixFile, "fix-file", "", "Path to JSON output from `vx-ramify extract-fix --out-json`")
	cmd.Flags().BoolVar(&yes, "yes", false, "Actually execute the commands against the original Virtax machines")
	cmd.Flags().BoolVar(&includeFailed, "include-failed", false, "Include ledger commands that exited non-zero when applying directly from a copy")
	return cmd
}
