package fork

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wellavelino/vx-ramify/internal/errs"
	"github.com/wellavelino/vx-ramify/internal/run"
	"github.com/wellavelino/vx-ramify/internal/virtax"
)

// MachineDiff summarizes runtime state differences between a baseline copy and
// a target copy for one machine role.
type MachineDiff struct {
	Role           string   `json:"role"`
	StartedProcs   []string `json:"started_procs,omitempty"`
	StoppedProcs   []string `json:"stopped_procs,omitempty"`
	BaseConns      int      `json:"base_conns"`
	TargetConns    int      `json:"target_conns"`
	ModifiedFiles  []string `json:"modified_files,omitempty"`
	ProbeErrorBase string   `json:"probe_error_base,omitempty"`
	ProbeErrorTgt  string   `json:"probe_error_target,omitempty"`
}

// DiffResult captures the runtime and command-ledger diff between two copies.
type DiffResult struct {
	Base     string        `json:"base"`
	Target   string        `json:"target"`
	Machines []MachineDiff `json:"machines"`
	Ledger   []LedgerEntry `json:"ledger,omitempty"` // commands run in Target after diverging from Base
}

const diffProbeScript = guestPath + `echo "===PROCS==="
ps -eo comm=,args= --no-headers 2>/dev/null | grep -v -E '^(ps|bash|sh|grep|timeout) ' | sort -u || true
echo "===CONNS==="
awk 'NR>1 && $4=="01" {n++} END {print n+0}' /proc/net/tcp /proc/net/tcp6 2>/dev/null || echo 0
echo "===FILES==="
SINCE="$1"
if [ -n "$SINCE" ]; then
  find /etc /opt /srv /app /var/lib -xdev -maxdepth 4 -type f -newermt "@$SINCE" ! -path /etc/hostname ! -path /etc/hosts ! -path /etc/resolv.conf 2>/dev/null | sort | head -n 50 || true
fi
`

type parsedDiffProbe struct {
	procs []string
	conns int
	files []string
}

func parseDiffProbe(out string) parsedDiffProbe {
	var res parsedDiffProbe
	section := ""
	for line := range strings.Lines(out) {
		line = strings.TrimSpace(line)
		switch line {
		case "===PROCS===":
			section = "procs"
			continue
		case "===CONNS===":
			section = "conns"
			continue
		case "===FILES===":
			section = "files"
			continue
		}
		if line == "" {
			continue
		}
		switch section {
		case "procs":
			res.procs = append(res.procs, line)
		case "conns":
			if n, err := strconv.Atoi(line); err == nil {
				res.conns += n
			}
		case "files":
			res.files = append(res.files, line)
		}
	}
	return res
}

// Diff compares runtime state (processes, open TCP connections, modified files)
// and command ledgers between baseCopy and targetCopy.
func (m *Manager) Diff(ctx context.Context, baseCopy, targetCopy string) (*DiffResult, error) {
	base, err := m.Show(baseCopy)
	if err != nil {
		return nil, err
	}
	target, err := m.Show(targetCopy)
	if err != nil {
		return nil, err
	}
	if !base.Ready || !target.Ready {
		return nil, errs.Refusedf("both copies must be ready to diff")
	}

	// Collect roles present in both copies.
	baseRoles := map[string]bool{}
	for _, cm := range base.Machines {
		baseRoles[cm.Role] = true
	}
	var roles []string
	for _, cm := range target.Machines {
		if baseRoles[cm.Role] {
			roles = append(roles, cm.Role)
		}
	}
	if len(roles) == 0 {
		return nil, errs.Refusedf("copies %q and %q share no common machine roles", baseCopy, targetCopy)
	}

	sinceUnix := ""
	if !target.TakenAt.IsZero() {
		sinceUnix = strconv.FormatInt(target.TakenAt.Unix(), 10)
	}

	diffs := make([]MachineDiff, len(roles))
	_ = inParallel(len(roles), func(i int) error {
		role := roles[i]
		md := MachineDiff{Role: role}
		bOut := limitedBuffer{left: 1 << 20}
		tOut := limitedBuffer{left: 1 << 20}
		var bErr, tErr error
		_ = inParallel(2, func(side int) error {
			if side == 0 {
				bErr = m.ExecRaw(ctx, baseCopy, role, strings.NewReader(diffProbeScript), &bOut, io.Discard, "timeout", "-k", "1", "10", "bash", "-s", "--", sinceUnix)
			} else {
				tErr = m.ExecRaw(ctx, targetCopy, role, strings.NewReader(diffProbeScript), &tOut, io.Discard, "timeout", "-k", "1", "10", "bash", "-s", "--", sinceUnix)
			}
			return nil
		})
		if bErr != nil {
			md.ProbeErrorBase = bErr.Error()
		}
		if tErr != nil {
			md.ProbeErrorTgt = tErr.Error()
		}
		bp := parseDiffProbe(bOut.buf.String())
		tp := parseDiffProbe(tOut.buf.String())
		md.BaseConns = bp.conns
		md.TargetConns = tp.conns
		md.StartedProcs, md.StoppedProcs = diffStringSets(bp.procs, tp.procs)
		md.ModifiedFiles = tp.files
		diffs[i] = md
		return nil
	})

	return &DiffResult{
		Base:     baseCopy,
		Target:   targetCopy,
		Machines: diffs,
		Ledger:   divergedLedger(base.Ledger, target.Ledger),
	}, nil
}

// divergedLedger returns the commands recorded in target after its shared
// prefix with base.
func divergedLedger(base, target []LedgerEntry) []LedgerEntry {
	common := 0
	for common < len(base) && common < len(target) &&
		base[common].Role == target[common].Role &&
		slices.Equal(base[common].Argv, target[common].Argv) {
		common++
	}
	return slices.Clone(target[common:])
}

func diffStringSets(before, after []string) (added, removed []string) {
	bset := map[string]bool{}
	for _, s := range before {
		bset[s] = true
	}
	aset := map[string]bool{}
	for _, s := range after {
		aset[s] = true
		if !bset[s] {
			added = append(added, s)
		}
	}
	for _, s := range before {
		if !aset[s] {
			removed = append(removed, s)
		}
	}
	slices.Sort(added)
	slices.Sort(removed)
	return added, removed
}

// CheckFunc judges a candidate copy from outside (returns passed=true on exit 0).
type CheckFunc func(ctx context.Context, copyName string, takenAt time.Time) (passed bool, output string, err error)

// ExtractOptions configures delta-debugged repair minimization.
type ExtractOptions struct {
	Copy      string    // repaired copy containing the command ledger
	Baseline  string    // untouched baseline copy to branch fresh trials from (defaults to Copy.Parent)
	Check     CheckFunc // external referee oracle
	MaxTrials int       // safety cap on trial branches (default 32)
	Jobs      int       // max concurrent ephemeral trial branches per ddmin round (default 2)
}

// ExtractResult is the verified minimal repair produced by delta debugging.
type ExtractResult struct {
	SourceCopy    string          `json:"source_copy"`
	Baseline      string          `json:"baseline"`
	OriginalSteps int             `json:"original_steps"`
	MinimalSteps  []LedgerEntry   `json:"minimal_steps"`
	DroppedSteps  int             `json:"dropped_steps"`
	Trials        int             `json:"trials"`
	Verified      bool            `json:"verified"`
	Originals     []OriginMachine `json:"originals"`
	Script        string          `json:"script"`
}

// ExtractFix runs Zeller's ddmin (delta debugging) over copy's command ledger
// by branching clean ephemeral copies from Baseline (zero pause on production!)
// and testing candidate subsets against the external Check referee.
func (m *Manager) ExtractFix(ctx context.Context, opts ExtractOptions) (*ExtractResult, error) {
	if opts.Check == nil {
		return nil, errs.Refusedf("extract-fix requires an external check command")
	}
	src, err := m.Show(opts.Copy)
	if err != nil {
		return nil, err
	}
	if len(src.Ledger) == 0 {
		return nil, errs.Refusedf("copy %q has no recorded commands in its ledger", opts.Copy)
	}
	baselineName := opts.Baseline
	if baselineName == "" {
		baselineName = src.Parent
	}
	if baselineName == "" {
		return nil, errs.Refusedf("specify --baseline <copy> (copy %q was not branched from a parent copy)", opts.Copy)
	}
	base, err := m.Show(baselineName)
	if err != nil {
		return nil, err
	}
	if !base.Ready {
		return nil, errs.Refusedf("baseline copy %q is not ready", baselineName)
	}

	// Only minimize commands executed after diverging from baseline.
	steps := divergedLedger(base.Ledger, src.Ledger)
	if len(steps) == 0 {
		return nil, errs.Refusedf("copy %q has no commands beyond baseline %q", opts.Copy, baselineName)
	}
	baseRoles := map[string]bool{}
	for _, cm := range base.Machines {
		baseRoles[cm.Role] = true
	}
	for _, st := range steps {
		if len(st.Argv) == 0 {
			return nil, errs.Refusedf("ledger entry #%d has empty argv", st.Seq)
		}
		if !baseRoles[st.Role] {
			return nil, errs.Refusedf("baseline %q has no machine role %q referenced by ledger entry #%d", baselineName, st.Role, st.Seq)
		}
	}

	maxTrials := opts.MaxTrials
	switch {
	case maxTrials == 0:
		maxTrials = 32
	case maxTrials < 2:
		return nil, errs.Refusedf("--max-trials must be at least 2 (need baseline and full-ledger verification)")
	}
	jobs := opts.Jobs
	switch {
	case jobs == 0:
		jobs = 2
	case jobs < 0:
		return nil, errs.Refusedf("--jobs must be at least 1")
	}

	// Capture baseline's Virtax Points ONCE so every ddmin trial boots from
	// bit-identical baseline RAM with zero repeated pauses on baseline.
	quiet := m.quietCopy()
	snap, err := quiet.captureBaseline(ctx, baselineName)
	if err != nil {
		return nil, fmt.Errorf("capture baseline %s: %w", baselineName, err)
	}
	defer func() {
		if rerr := quiet.removeBaselineSnapshot(ctx, snap); rerr != nil {
			m.logf("warning: failed to remove extract-fix baseline points: %v", rerr)
		}
	}()

	var (
		stateMu sync.Mutex
		logMu   sync.Mutex
	)
	trials := 0
	memo := map[string]bool{}
	prefix := "dd-" + randomHex(4)
	logLine := func(format string, args ...any) {
		logMu.Lock()
		defer logMu.Unlock()
		m.logf(format, args...)
	}

	testSubset := func(runCtx context.Context, indices []int) (bool, error) {
		if runCtx.Err() != nil {
			return false, runCtx.Err()
		}
		key := indexKey(indices)
		stateMu.Lock()
		if prev, ok := memo[key]; ok {
			stateMu.Unlock()
			return prev, nil
		}
		if trials >= maxTrials {
			stateMu.Unlock()
			return false, nil
		}
		trials++
		trialNum := trials
		stateMu.Unlock()

		tmpName := fmt.Sprintf("%s-%d", prefix, trialNum)
		cp, err := quiet.bootFromSnapshot(runCtx, snap, tmpName)
		if err != nil {
			if runCtx.Err() != nil {
				return false, runCtx.Err()
			}
			return false, fmt.Errorf("trial %d boot: %w", trialNum, err)
		}
		defer func() {
			clean, cancel := virtax.CleanupContext(runCtx)
			defer cancel()
			if _, derr := quiet.Destroy(clean, []string{tmpName}); derr != nil {
				logLine("warning: failed to clean up extract-fix trial branch %s: %v", tmpName, derr)
			}
		}()

		for _, idx := range indices {
			if runCtx.Err() != nil {
				return false, runCtx.Err()
			}
			st := steps[idx]
			_ = quiet.ExecRaw(runCtx, tmpName, st.Role, nil, io.Discard, io.Discard, st.Argv...)
		}
		passed, _, cerr := opts.Check(runCtx, tmpName, cp.TakenAt)
		if runCtx.Err() != nil {
			return false, runCtx.Err()
		}
		if cerr != nil {
			return false, fmt.Errorf("trial %d check: %w", trialNum, cerr)
		}
		verdict := "FAIL"
		if passed {
			verdict = "PASS"
		}
		logLine("extract-fix trial %d: %d/%d steps -> %s", trialNum, len(indices), len(steps), verdict)
		stateMu.Lock()
		memo[key] = passed
		stateMu.Unlock()
		return passed, nil
	}

	// Sanity check 1: baseline alone must NOT already pass.
	if emptyOK, err := testSubset(ctx, nil); err != nil {
		return nil, err
	} else if emptyOK {
		return nil, errs.Refusedf("baseline %q already passes the check without any repair commands", baselineName)
	}

	allIdx := make([]int, len(steps))
	for i := range steps {
		allIdx[i] = i
	}
	// Sanity check 2: full ledger must reproduce the passing fix on a fresh branch.
	if fullOK, err := testSubset(ctx, allIdx); err != nil {
		return nil, err
	} else if !fullOK {
		return nil, errs.FailedError(fmt.Errorf("replaying all %d commands from %q on a fresh branch did not pass the check", len(steps), opts.Copy))
	}

	minimalIdx, err := ddminParallel(ctx, allIdx, jobs, testSubset)
	if err != nil {
		return nil, err
	}
	minimal := make([]LedgerEntry, len(minimalIdx))
	for i, idx := range minimalIdx {
		minimal[i] = steps[idx]
	}

	stateMu.Lock()
	totalTrials := trials
	stateMu.Unlock()
	return &ExtractResult{
		SourceCopy:    opts.Copy,
		Baseline:      baselineName,
		OriginalSteps: len(steps),
		MinimalSteps:  minimal,
		DroppedSteps:  len(steps) - len(minimal),
		Trials:        totalTrials,
		Verified:      true,
		Originals:     slices.Clone(src.Originals),
		Script:        RenderFixScript(src.Originals, minimal),
	}, nil
}

// ddmin implements Andreas Zeller's delta-debugging minimization algorithm over
// an ordered slice of step indices, memoizing tested subsets to minimize Virtax
// branch trials.
func ddmin(subset []int, test func([]int) (bool, error)) ([]int, error) {
	return ddminParallel(context.Background(), subset, 1, func(_ context.Context, cand []int) (bool, error) {
		return test(cand)
	})
}

// ddminParallel runs Zeller's ddmin algorithm with up to jobs concurrent
// candidate evaluations per round, canceling losing sibling trials as soon as
// any candidate in the round passes.
func ddminParallel(ctx context.Context, subset []int, jobs int, test func(context.Context, []int) (bool, error)) ([]int, error) {
	if jobs < 1 {
		jobs = 1
	}
	var mu sync.Mutex
	memo := map[string]bool{}

	evalOne := func(runCtx context.Context, cand []int) (bool, error) {
		k := indexKey(cand)
		mu.Lock()
		if v, ok := memo[k]; ok {
			mu.Unlock()
			return v, nil
		}
		mu.Unlock()
		ok, err := test(runCtx, cand)
		if err != nil {
			return false, err
		}
		if runCtx.Err() == nil {
			mu.Lock()
			memo[k] = ok
			mu.Unlock()
		}
		return ok, nil
	}

	findPassing := func(cands [][]int) ([]int, bool, error) {
		if len(cands) == 0 {
			return nil, false, nil
		}
		if jobs == 1 || len(cands) == 1 {
			for _, cand := range cands {
				ok, err := evalOne(ctx, cand)
				if err != nil {
					return nil, false, err
				}
				if ok {
					return cand, true, nil
				}
			}
			return nil, false, nil
		}

		// Fast path: check memoized results in deterministic order first.
		var pending [][]int
		mu.Lock()
		for _, cand := range cands {
			if v, ok := memo[indexKey(cand)]; ok {
				if v {
					mu.Unlock()
					return cand, true, nil
				}
				continue
			}
			pending = append(pending, cand)
		}
		mu.Unlock()
		if len(pending) == 0 {
			return nil, false, nil
		}

		roundCtx, cancelRound := context.WithCancel(ctx)
		defer cancelRound()

		sem := make(chan struct{}, min(jobs, len(pending)))
		var (
			wg       sync.WaitGroup
			resMu    sync.Mutex
			winIdx   = -1
			firstErr error
		)
	loop:
		for i, cand := range pending {
			select {
			case <-roundCtx.Done():
				break loop
			case sem <- struct{}{}:
			}
			if roundCtx.Err() != nil {
				<-sem
				break loop
			}
			wg.Go(func() {
				defer func() { <-sem }()
				ok, err := evalOne(roundCtx, cand)
				resMu.Lock()
				defer resMu.Unlock()
				if err != nil {
					// Ignore cancellations triggered by a winning sibling in this round.
					if ctx.Err() != nil || !errors.Is(err, context.Canceled) {
						if firstErr == nil {
							firstErr = err
						}
					}
					return
				}
				if ok && (winIdx < 0 || i < winIdx) {
					winIdx = i
					cancelRound()
				}
			})
		}
		wg.Wait()

		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		if winIdx >= 0 {
			return pending[winIdx], true, nil
		}
		if firstErr != nil {
			return nil, false, firstErr
		}
		return nil, false, nil
	}

	n := 2
	cur := slices.Clone(subset)
	for len(cur) >= 2 {
		if n > len(cur) {
			n = len(cur)
		}
		chunks := splitChunks(cur, n)

		// 1. Try each individual chunk alone.
		if win, ok, err := findPassing(chunks); err != nil {
			return nil, err
		} else if ok {
			cur = win
			n = 2
			continue
		}

		// 2. Try each complement (cur minus one chunk). For n==2, complements are
		// identical to the two chunks already tested above.
		if n > 2 {
			var comps [][]int
			for i := range chunks {
				if comp := complement(chunks, i); len(comp) > 0 {
					comps = append(comps, comp)
				}
			}
			if win, ok, err := findPassing(comps); err != nil {
				return nil, err
			} else if ok {
				cur = win
				n = max(n-1, 2)
				continue
			}
		}

		// 3. Increase granularity until single elements.
		if n >= len(cur) {
			break
		}
		n = min(n*2, len(cur))
	}
	return cur, nil
}

func splitChunks(items []int, n int) [][]int {
	var out [][]int
	base := len(items) / n
	rem := len(items) % n
	pos := 0
	for i := range n {
		sz := base
		if i < rem {
			sz++
		}
		if sz == 0 {
			continue
		}
		out = append(out, slices.Clone(items[pos:pos+sz]))
		pos += sz
	}
	return out
}

func complement(chunks [][]int, skip int) []int {
	var out []int
	for i, ch := range chunks {
		if i == skip {
			continue
		}
		out = append(out, ch...)
	}
	return out
}

func indexKey(indices []int) string {
	var b strings.Builder
	for i, idx := range indices {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.Itoa(idx))
	}
	return b.String()
}

// RenderFixScript generates a self-contained shell script applying steps to
// the original Virtax machines via `vx machine exec`.
func RenderFixScript(originals []OriginMachine, steps []LedgerEntry) string {
	byRole := map[string]OriginMachine{}
	for _, o := range originals {
		byRole[o.Role] = o
	}
	var b strings.Builder
	b.WriteString("#!/usr/bin/env bash\n")
	b.WriteString("# Verified minimal repair extracted by vx-ramify\n")
	b.WriteString("set -euo pipefail\n\n")
	for _, st := range steps {
		target := st.Role
		if o, ok := byRole[st.Role]; ok && o.Instance != "" {
			target = o.Instance
			fmt.Fprintf(&b, "# role: %s (%s)\n", o.Role, o.Name)
		}
		b.WriteString("vx machine exec " + shellQuote(target) + " --no-terminal --")
		for _, a := range st.Argv {
			b.WriteByte(' ')
			b.WriteString(shellQuote(a))
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for _, r := range s {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || strings.ContainsRune("@%_+=:,./-", r)) {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

const applyMaxOutput = 1 << 20 // 1 MiB cap per applied step

// boundedOutput captures up to limit bytes safely across concurrent stdout and
// stderr writes without returning write errors that could SIGPIPE a live command.
type boundedOutput struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *boundedOutput) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if rem := b.limit - b.buf.Len(); rem > 0 {
		take := min(rem, len(p))
		b.buf.Write(p[:take])
		if take < len(p) {
			b.truncated = true
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	return len(p), nil
}

func (b *boundedOutput) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.truncated {
		return b.buf.String()
	}
	return b.buf.String() + "\n... [output truncated] ..."
}

// ApplyOptions configures replaying repair steps onto the original Virtax VMs.
type ApplyOptions struct {
	Originals   []OriginMachine
	Steps       []LedgerEntry
	ApplyNow    bool // false = dry-run plan only; true = execute against originals
	AllowFailed bool // allow ledger steps whose recorded ExitCode != 0
}

// ApplyStep describes one step executed (or planned) against an original VM.
type ApplyStep struct {
	Seq      int      `json:"seq"`
	Role     string   `json:"role"`
	Instance string   `json:"instance"`
	Argv     []string `json:"argv"`
	ExitCode int      `json:"exit_code,omitempty"`
	Output   string   `json:"output,omitempty"`
}

// ApplyResult summarizes a dry-run or live apply onto the original Virtax VMs.
type ApplyResult struct {
	DryRun  bool        `json:"dry_run"`
	Applied bool        `json:"applied"`
	Steps   []ApplyStep `json:"steps"`
}

// Apply replays steps onto the original Virtax machines recorded in opts.Originals.
// When opts.ApplyNow is false, it returns the dry-run plan without running anything.
func (m *Manager) Apply(ctx context.Context, opts ApplyOptions) (*ApplyResult, error) {
	if len(opts.Steps) == 0 {
		return nil, errs.Refusedf("no repair steps to apply")
	}
	byRole := map[string]OriginMachine{}
	for _, o := range opts.Originals {
		byRole[o.Role] = o
	}
	plan := make([]ApplyStep, len(opts.Steps))
	for i, st := range opts.Steps {
		if len(st.Argv) == 0 {
			return nil, errs.Refusedf("repair step %d has empty command argv", i+1)
		}
		if st.ExitCode != 0 && !opts.AllowFailed {
			return nil, errs.Refusedf("repair step %d (%s) exited with status %d in the copy; run `vx-ramify extract-fix` or pass --include-failed", i+1, st.Role, st.ExitCode)
		}
		orig, ok := byRole[st.Role]
		if !ok || orig.Instance == "" {
			return nil, errs.Refusedf("no original Virtax machine recorded for role %q", st.Role)
		}
		plan[i] = ApplyStep{
			Seq:      i + 1,
			Role:     st.Role,
			Instance: orig.Instance,
			Argv:     slices.Clone(st.Argv),
		}
	}
	res := &ApplyResult{DryRun: !opts.ApplyNow, Steps: plan}
	if !opts.ApplyNow {
		return res, nil
	}

	// Verify every target original VM still exists, is running, and has not changed identity.
	machines, err := m.Client.Machines(ctx)
	if err != nil {
		return nil, errs.Preflightf("verify original Virtax machines before apply: %v", err)
	}
	byID := make(map[string]virtax.Machine, len(machines))
	for _, vm := range machines {
		byID[vm.ID] = vm
	}
	verified := map[string]bool{}
	for _, st := range res.Steps {
		if verified[st.Instance] {
			continue
		}
		verified[st.Instance] = true
		vm, exists := byID[st.Instance]
		if !exists {
			return nil, errs.Preflightf("original Virtax machine %s (role %s) no longer exists", st.Instance, st.Role)
		}
		if vm.Phase != virtax.PhaseRunning {
			return nil, errs.Refusedf("original Virtax machine %s (role %s) is %s, not running", st.Instance, st.Role, vm.Phase)
		}
		if orig := byRole[st.Role]; orig.Name != "" && vm.Name != orig.Name {
			return nil, errs.Refusedf("original Virtax machine %s (role %s) is now named %q, expected %q", st.Instance, st.Role, vm.Name, orig.Name)
		}
	}

	for i := range res.Steps {
		st := &res.Steps[i]
		out := &boundedOutput{limit: applyMaxOutput}
		err := m.Client.ExecWithLog(ctx, st.Instance, nil, out, out, st.Argv...)
		st.Output = out.String()
		if err != nil {
			var ee *run.ExitError
			if errors.As(err, &ee) {
				st.ExitCode = ee.Code
			} else {
				st.ExitCode = 1
			}
			return res, fmt.Errorf("apply step %d (%s/%s): %w", st.Seq, st.Role, st.Instance, err)
		}
	}
	res.Applied = true
	return res, nil
}
