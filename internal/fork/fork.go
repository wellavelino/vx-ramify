package fork

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/wellavelino/vx-ramify/internal/errs"
	"github.com/wellavelino/vx-ramify/internal/virtax"
)

// Manager orchestrates live multi-VM forks, branches, diffs, and repairs on Virtax.
type Manager struct {
	StateDir  string
	Client    virtax.Cluster
	Preserver ConnPreserver // defaults to NFTPreserver{} when nil
	Now       func() time.Time
	Sleep     func(context.Context, time.Duration) error
	Logf      func(format string, args ...any)
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *Manager) sleep(ctx context.Context, d time.Duration) error {
	if m.Sleep != nil {
		return m.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (m *Manager) logf(format string, args ...any) {
	if m.Logf != nil {
		m.Logf(format, args...)
	}
}

func (m *Manager) preserver() ConnPreserver {
	if m.Preserver != nil {
		return m.Preserver
	}
	return NFTPreserver{}
}

// quietCopy returns a shallow Manager clone with progress logging silenced
// (used for internal ephemeral ddmin trial branches).
func (m *Manager) quietCopy() *Manager {
	cp := *m
	cp.Logf = nil
	return &cp
}

// ForkSelector selects the running Virtax machines to snapshot together.
type ForkSelector struct {
	Machines []string // explicit machine names or IDs
	Network  string   // all running machines on this Virtax network ID
	Label    string   // all running machines matching key=value
}

// ForkResult summarizes a completed Fork or Branch operation.
type ForkResult struct {
	Parent   string           `json:"parent,omitempty"`
	Roles    []string         `json:"roles"`
	TakenAt  time.Time        `json:"taken_at"`
	PausedMs map[string]int64 `json:"paused_ms"`
	Copies   []*Copy          `json:"copies"`
	Warnings []string         `json:"warnings,omitempty"`
	Timings  map[string]int64 `json:"timings_ms"`
}

// DestroyResult lists copies removed by Destroy.
type DestroyResult struct {
	Destroyed []string `json:"destroyed"`
}

type sourceVM struct {
	role     string
	instance string
	name     string
	addrs    []netip.Addr
	origin   OriginMachine
}

// freezeTimeout bounds the stop-the-world pause+capture window before originals
// are unconditionally resumed.
var freezeTimeout = 30 * time.Second

// waitAgentTimeout bounds how long we wait for a booted copy VM's guest agent.
var waitAgentTimeout = 2 * time.Minute

// waitAgentInterval is how often we ping a newly started copy VM.
var waitAgentInterval = 50 * time.Millisecond

const resumeTries = 3

func inParallel(n int, f func(i int) error) error {
	all := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { all[i] = f(i) })
	}
	wg.Wait()
	return errors.Join(all...)
}

func repeated(names []string) string {
	for i, n := range names {
		if slices.Contains(names[:i], n) {
			return n
		}
	}
	return ""
}

// ValidateCopyNames validates copy names and `<copy>-<role>` lengths before
// executing a fork or starting an on-alert listener.
func ValidateCopyNames(roles, names []string) error {
	return checkCopyNames(roles, names)
}

func checkCopyNames(roles, names []string) error {
	if len(names) == 0 {
		return errs.Refusedf("specify at least one copy name")
	}
	if len(roles) == 0 {
		return errs.Refusedf("no source machines selected")
	}
	if dup := repeated(names); dup != "" {
		return errs.Refusedf("copy name %q specified twice", dup)
	}
	if dup := repeated(roles); dup != "" {
		return errs.Refusedf("duplicate machine role %q; assign distinct names or --known-as aliases", dup)
	}
	for _, name := range names {
		if err := ValidName(name); err != nil {
			return &errs.Error{Kind: errs.Refused, Err: err}
		}
		for _, role := range roles {
			if err := ValidName((&Copy{Name: name}).MachineName(role)); err != nil {
				return &errs.Error{Kind: errs.Refused, Err: err}
			}
		}
	}
	return nil
}

func (m *Manager) resolveSelector(ctx context.Context, sel ForkSelector) (all []virtax.Machine, chosen []virtax.Machine, err error) {
	all, err = m.Client.Machines(ctx)
	if err != nil {
		return nil, nil, errs.Preflightf("list Virtax machines: %v", err)
	}
	chosen, err = virtax.SelectMachines(all, sel.Machines, sel.Network, sel.Label)
	if err != nil {
		return nil, nil, errs.Refusedf("%v", err)
	}
	return all, chosen, nil
}

// ResolveSelector queries Virtax once and validates that the selector resolves
// to running machines suitable for forking.
func (m *Manager) ResolveSelector(ctx context.Context, sel ForkSelector) ([]virtax.Machine, error) {
	_, chosen, err := m.resolveSelector(ctx, sel)
	return chosen, err
}

// Fork snapshots running Virtax machines selected by sel at one coordinated moment
// and starts one isolated copy per name, preserving open inter-VM TCP connections.
func (m *Manager) Fork(ctx context.Context, sel ForkSelector, names []string) (*ForkResult, error) {
	allMachines, chosen, err := m.resolveSelector(ctx, sel)
	if err != nil {
		return nil, err
	}
	sources := make([]sourceVM, len(chosen))
	for i, vm := range chosen {
		role := vm.Role()
		var addrs []netip.Addr
		if a := vm.Address(); a.Is4() {
			addrs = []netip.Addr{a}
		}
		sources[i] = sourceVM{
			role:     role,
			instance: vm.ID,
			name:     vm.Name,
			addrs:    addrs,
			origin: OriginMachine{
				Role:     role,
				Instance: vm.ID,
				Name:     vm.Name,
				Address:  addrString(vm.Address()),
			},
		}
	}
	return m.forkSources(ctx, "", sources, nil, allMachines, names, nil)
}

// Branch forks an existing running Copy into one or more child copies with ZERO
// pause on the production originals. Child copies inherit the parent's Originals
// mapping (for `apply`) and command Ledger snapshot up to the branch point, and
// preserve live TCP connections across generations.
//
// The parent lock is released immediately after Virtax Points finish capturing
// (before child VMs finish booting) so concurrent commands and branches off the
// parent copy are only serialized for the brief snapshot window.
func (m *Manager) Branch(ctx context.Context, fromCopy string, names []string) (*ForkResult, error) {
	if slices.Contains(names, fromCopy) {
		return nil, errs.Refusedf("branch target name cannot be the parent copy %q", fromCopy)
	}
	unlockParent, err := m.lockCopyWait(ctx, fromCopy)
	if err != nil {
		return nil, err
	}
	var releaseOnce sync.Once
	releaseParent := func() { releaseOnce.Do(unlockParent) }
	defer releaseParent()

	parent, err := m.Show(fromCopy)
	if err != nil {
		return nil, err
	}
	if !parent.Ready {
		return nil, errs.Refusedf("copy %q is not ready and cannot be branched", fromCopy)
	}
	allMachines, err := m.Client.Machines(ctx)
	if err != nil {
		return nil, errs.Preflightf("list Virtax machines: %v", err)
	}
	byID := map[string]virtax.Machine{}
	for _, vm := range allMachines {
		byID[vm.ID] = vm
	}
	sources := make([]sourceVM, len(parent.Machines))
	for i, pm := range parent.Machines {
		vm, ok := byID[pm.Instance]
		if !ok {
			return nil, errs.Preflightf("parent copy %s machine %s (%s) no longer exists in Virtax", fromCopy, pm.Role, pm.Instance)
		}
		if vm.Phase != virtax.PhaseRunning {
			return nil, errs.Refusedf("parent copy %s machine %s (%s) is %s, not running", fromCopy, pm.Role, pm.Instance, vm.Phase)
		}
		origin := OriginMachine{Role: pm.Role, Instance: pm.Instance, Name: vm.Name, Address: addrString(vm.Address())}
		if i < len(parent.Originals) {
			origin = parent.Originals[i]
		}
		sources[i] = sourceVM{
			role:     pm.Role,
			instance: pm.Instance,
			name:     vm.Name,
			addrs:    pm.KnownAddrs(vm.Address()),
			origin:   origin,
		}
	}
	return m.forkSources(ctx, fromCopy, sources, slices.Clone(parent.Ledger), allMachines, names, releaseParent)
}

func (m *Manager) forkSources(ctx context.Context, parentName string, sources []sourceVM, inheritedLedger []LedgerEntry, existingMachines []virtax.Machine, names []string, onCaptured func()) (out *ForkResult, err error) {
	start := m.now()
	roles := make([]string, len(sources))
	originals := make([]OriginMachine, len(sources))
	srcAddrs := make([][]netip.Addr, len(sources))
	for i, s := range sources {
		roles[i] = s.role
		originals[i] = s.origin
		srcAddrs[i] = s.addrs
	}
	if err := checkCopyNames(roles, names); err != nil {
		return nil, err
	}

	copies := make([]*Copy, len(names))
	for i, name := range names {
		unlock, lerr := m.lockCopy(name)
		if lerr != nil {
			return nil, lerr
		}
		defer unlock()
		if _, rerr := m.readCopy(name); rerr == nil {
			return nil, errs.Refusedf("copy %q already exists; destroy it first with `vx-ramify destroy %s --yes`", name, name)
		} else if !errors.Is(rerr, os.ErrNotExist) {
			return nil, rerr
		}
		cp := &Copy{
			Name:      name,
			Parent:    parentName,
			CreatedAt: start.UTC(),
			Originals: slices.Clone(originals),
			Machines:  make([]CopyMachine, len(sources)),
			Ledger:    slices.Clone(inheritedLedger),
		}
		for k, s := range sources {
			var aliases []string
			for _, a := range s.addrs {
				aliases = append(aliases, a.String())
			}
			cp.Machines[k] = CopyMachine{Role: s.role, Aliases: aliases}
		}
		copies[i] = cp
	}

	existingDisks, err := m.Client.Disks(ctx)
	if err != nil {
		return nil, errs.Preflightf("list Virtax disks: %v", err)
	}
	if err := checkLeftovers(copies, existingMachines, existingDisks); err != nil {
		return nil, err
	}

	res := &ForkResult{
		Parent:   parentName,
		Roles:    roles,
		PausedMs: map[string]int64{},
		Copies:   copies,
		Timings:  map[string]int64{},
	}
	phase := start
	timed := func(label string) {
		now := m.now()
		res.Timings[label] = now.Sub(phase).Milliseconds()
		phase = now
	}
	timed("preflight")

	defer func() {
		if err == nil {
			return
		}
		all := []error{err}
		out = &ForkResult{Parent: parentName, Roles: roles}
		derrs := make([]error, len(copies))
		_ = inParallel(len(copies), func(i int) error {
			clean, cancel := virtax.CleanupContext(ctx)
			defer cancel()
			derrs[i] = m.destroyCopy(clean, copies[i])
			return nil
		})
		for i, derr := range derrs {
			if derr != nil {
				out.Copies = append(out.Copies, copies[i])
				all = append(all, fmt.Errorf("copy %s cleanup incomplete (run `vx-ramify destroy %s --yes`): %w", copies[i].Name, copies[i].Name, derr))
			}
		}
		err = &errs.Error{Kind: errs.Failed, Err: errors.Join(all...)}
	}()

	// 1. Create one isolated Virtax network per copy in parallel.
	if err = inParallel(len(copies), func(i int) error {
		cp := copies[i]
		if err := m.writeCopy(cp); err != nil {
			return err
		}
		netID, err := m.Client.CreateNetwork(ctx, cp.NetworkName())
		if err != nil {
			return fmt.Errorf("create network %s: %w", cp.NetworkName(), err)
		}
		cp.Network = netID
		return m.writeCopy(cp)
	}); err != nil {
		return nil, err
	}
	timed("networks")

	// 2. Coordinated stop-the-world pause -> capture -> resume.
	m.logf("pausing %s for coordinated snapshot", strings.Join(roles, ", "))
	points, err := m.freeze(ctx, sources, res)
	timed("pause")
	keptPoints := slices.DeleteFunc(slices.Clone(points), func(p string) bool { return p == "" })
	for _, cp := range copies {
		cp.TakenAt = res.TakenAt
		cp.Points = slices.Clone(keptPoints)
		err = errors.Join(err, m.writeCopy(cp))
	}
	if err != nil {
		return nil, err
	}

	// 3. Wait for points and resolve boot disks in parallel (source VMs are already running again).
	m.logf("%s resumed; waiting for Virtax points", strings.Join(roles, ", "))
	boots := make([]string, len(points))
	if err = inParallel(len(points), func(i int) error {
		if err := m.Client.WaitPoint(ctx, points[i]); err != nil {
			return err
		}
		var berr error
		boots[i], berr = m.Client.BootDisk(ctx, points[i])
		return berr
	}); err != nil {
		return nil, err
	}
	timed("save")

	// Parent VMs are no longer touched after their Points are ready.
	if onCaptured != nil {
		onCaptured()
	}

	// 4. Per-copy pipelined start + waitAgent + ConnPreserver!
	m.logf("starting %s on isolated networks (per-copy pipelined)", strings.Join(names, ", "))
	kerrs := make([]error, len(copies))
	preserver := m.preserver()
	if err = inParallel(len(copies), func(ci int) error {
		kerr, serr := m.startCopyMachines(ctx, copies[ci], sources, srcAddrs, points, boots, preserver)
		kerrs[ci] = kerr
		return serr
	}); err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	timed("start_and_conns")

	// 5. Remove temporary Virtax points (copies already booted keep running via CoW).
	clean, cancel := virtax.CleanupContext(ctx)
	defer cancel()
	perr := inParallel(len(points), func(i int) error {
		return m.Client.RemovePoint(clean, points[i])
	})

	for i, kerr := range kerrs {
		if kerr == nil {
			continue
		}
		msg := fmt.Sprintf("copy %s: open TCP connections could not be preserved (apps will reconnect): %v", copies[i].Name, kerr)
		res.Warnings = append(res.Warnings, msg)
		m.logf("warning: %s", msg)
	}
	if perr != nil {
		msg := fmt.Sprintf("temporary points %s were left behind; destroy will remove them: %v", strings.Join(points, ", "), perr)
		res.Warnings = append(res.Warnings, msg)
		m.logf("warning: %s", msg)
	}

	for _, cp := range copies {
		cp.Ready = true
		if perr == nil {
			cp.Points = nil
		}
		if err = m.writeCopy(cp); err != nil {
			return nil, err
		}
	}
	timed("finish")
	res.Timings["total"] = m.now().Sub(start).Milliseconds()
	return res, nil
}

func (m *Manager) startCopyMachines(ctx context.Context, cp *Copy, sources []sourceVM, srcAddrs [][]netip.Addr, points, boots []string, preserver ConnPreserver) (kerr, err error) {
	var mu sync.Mutex
	if err := inParallel(len(sources), func(k int) error {
		spec := virtax.CopySpec{
			Name:    cp.MachineName(sources[k].role),
			Tag:     cp.MachineTag(sources[k].role),
			KnownAs: sources[k].role,
			Network: cp.Network,
		}
		diskID, err := m.Client.CopyDisk(ctx, boots[k], spec.Name, spec.Tag)
		if err != nil {
			return fmt.Errorf("copy %s/%s disk: %w", cp.Name, sources[k].role, err)
		}
		spec.Disk = diskID
		vmID, err := m.Client.StartCopy(ctx, points[k], spec)
		if err != nil {
			clean, cancel := virtax.CleanupContext(ctx)
			defer cancel()
			_ = m.Client.RemoveDisk(clean, diskID)
			return fmt.Errorf("copy %s/%s start: %w", cp.Name, sources[k].role, err)
		}
		mu.Lock()
		cp.Machines[k].Instance = vmID
		werr := m.writeCopy(cp)
		mu.Unlock()
		if werr != nil {
			return werr
		}
		if err := m.waitAgent(ctx, vmID); err != nil {
			return fmt.Errorf("copy %s/%s guest agent: %w", cp.Name, sources[k].role, err)
		}
		return nil
	}); err != nil {
		return nil, err
	}

	list, lerr := m.Client.Machines(ctx)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if lerr != nil {
		return lerr, nil
	}
	nets, nerr := connNets(list, srcAddrs, cp)
	if nerr != nil {
		return nerr, nil
	}
	for k := range cp.Machines {
		cp.Machines[k].Address = nets[k].Now.String()
	}
	cp.Connections, kerr = preserver.Preserve(ctx, m.Client, cp, nets)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return kerr, nil
}

// baselineSnapshot holds a single captured Point set of a baseline copy so
// ExtractFix can boot multiple bit-identical ephemeral ddmin trial branches
// without re-pausing or drifting the baseline between trials.
type baselineSnapshot struct {
	parentName      string
	sources         []sourceVM
	roles           []string
	originals       []OriginMachine
	srcAddrs        [][]netip.Addr
	inheritedLedger []LedgerEntry
	points          []string
	boots           []string
	takenAt         time.Time
}

func (m *Manager) captureBaseline(ctx context.Context, fromCopy string) (*baselineSnapshot, error) {
	unlockParent, err := m.lockCopyWait(ctx, fromCopy)
	if err != nil {
		return nil, err
	}
	defer unlockParent()

	parent, err := m.Show(fromCopy)
	if err != nil {
		return nil, err
	}
	if !parent.Ready {
		return nil, errs.Refusedf("baseline copy %q is not ready", fromCopy)
	}
	allMachines, err := m.Client.Machines(ctx)
	if err != nil {
		return nil, errs.Preflightf("list Virtax machines: %v", err)
	}
	byID := map[string]virtax.Machine{}
	for _, vm := range allMachines {
		byID[vm.ID] = vm
	}
	sources := make([]sourceVM, len(parent.Machines))
	roles := make([]string, len(parent.Machines))
	originals := make([]OriginMachine, len(parent.Machines))
	srcAddrs := make([][]netip.Addr, len(parent.Machines))
	for i, pm := range parent.Machines {
		vm, ok := byID[pm.Instance]
		if !ok {
			return nil, errs.Preflightf("baseline copy %s machine %s (%s) no longer exists in Virtax", fromCopy, pm.Role, pm.Instance)
		}
		if vm.Phase != virtax.PhaseRunning {
			return nil, errs.Refusedf("baseline copy %s machine %s (%s) is %s, not running", fromCopy, pm.Role, pm.Instance, vm.Phase)
		}
		origin := OriginMachine{Role: pm.Role, Instance: pm.Instance, Name: vm.Name, Address: addrString(vm.Address())}
		if i < len(parent.Originals) {
			origin = parent.Originals[i]
		}
		addrs := pm.KnownAddrs(vm.Address())
		sources[i] = sourceVM{
			role:     pm.Role,
			instance: pm.Instance,
			name:     vm.Name,
			addrs:    addrs,
			origin:   origin,
		}
		roles[i] = pm.Role
		originals[i] = origin
		srcAddrs[i] = addrs
	}

	res := &ForkResult{Parent: fromCopy, Roles: roles, PausedMs: map[string]int64{}, Timings: map[string]int64{}}
	points, err := m.freeze(ctx, sources, res)
	keptPoints := slices.DeleteFunc(slices.Clone(points), func(p string) bool { return p == "" })
	cleanupPoints := func() {
		if len(keptPoints) == 0 {
			return
		}
		clean, cancel := virtax.CleanupContext(ctx)
		defer cancel()
		_ = inParallel(len(keptPoints), func(i int) error {
			return m.Client.RemovePoint(clean, keptPoints[i])
		})
	}
	if err != nil {
		cleanupPoints()
		return nil, err
	}

	boots := make([]string, len(points))
	if err := inParallel(len(points), func(i int) error {
		if err := m.Client.WaitPoint(ctx, points[i]); err != nil {
			return err
		}
		var berr error
		boots[i], berr = m.Client.BootDisk(ctx, points[i])
		return berr
	}); err != nil {
		cleanupPoints()
		return nil, err
	}

	return &baselineSnapshot{
		parentName:      fromCopy,
		sources:         sources,
		roles:           roles,
		originals:       originals,
		srcAddrs:        srcAddrs,
		inheritedLedger: slices.Clone(parent.Ledger),
		points:          points,
		boots:           boots,
		takenAt:         res.TakenAt,
	}, nil
}

func (m *Manager) removeBaselineSnapshot(ctx context.Context, snap *baselineSnapshot) error {
	if snap == nil || len(snap.points) == 0 {
		return nil
	}
	clean, cancel := virtax.CleanupContext(ctx)
	defer cancel()
	return inParallel(len(snap.points), func(i int) error {
		if snap.points[i] == "" {
			return nil
		}
		return m.Client.RemovePoint(clean, snap.points[i])
	})
}

// bootFromSnapshot boots one ephemeral trial copy directly from a retained
// baselineSnapshot without pausing the baseline again. The trial copy does NOT
// own snap.points, so destroying the trial copy leaves snap intact for sibling
// and subsequent trials.
func (m *Manager) bootFromSnapshot(ctx context.Context, snap *baselineSnapshot, name string) (out *Copy, err error) {
	if err := checkCopyNames(snap.roles, []string{name}); err != nil {
		return nil, err
	}
	unlock, err := m.lockCopy(name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if _, rerr := m.readCopy(name); rerr == nil {
		return nil, errs.Refusedf("copy %q already exists; destroy it first with `vx-ramify destroy %s --yes`", name, name)
	} else if !errors.Is(rerr, os.ErrNotExist) {
		return nil, rerr
	}

	cp := &Copy{
		Name:      name,
		Parent:    snap.parentName,
		CreatedAt: m.now().UTC(),
		TakenAt:   snap.takenAt,
		Originals: slices.Clone(snap.originals),
		Machines:  make([]CopyMachine, len(snap.sources)),
		Ledger:    slices.Clone(snap.inheritedLedger),
	}
	for k, s := range snap.sources {
		var aliases []string
		for _, a := range s.addrs {
			aliases = append(aliases, a.String())
		}
		cp.Machines[k] = CopyMachine{Role: s.role, Aliases: aliases}
	}

	defer func() {
		if err == nil {
			return
		}
		clean, cancel := virtax.CleanupContext(ctx)
		defer cancel()
		if derr := m.destroyCopy(clean, cp); derr != nil {
			err = errors.Join(err, fmt.Errorf("trial copy %s cleanup incomplete: %w", cp.Name, derr))
		}
	}()

	if err = m.writeCopy(cp); err != nil {
		return nil, err
	}
	netID, err := m.Client.CreateNetwork(ctx, cp.NetworkName())
	if err != nil {
		return nil, fmt.Errorf("create network %s: %w", cp.NetworkName(), err)
	}
	cp.Network = netID
	if err = m.writeCopy(cp); err != nil {
		return nil, err
	}

	if kerr, serr := m.startCopyMachines(ctx, cp, snap.sources, snap.srcAddrs, snap.points, snap.boots, m.preserver()); serr != nil {
		return nil, serr
	} else if kerr != nil {
		m.logf("warning: copy %s: open TCP connections could not be preserved: %v", cp.Name, kerr)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	cp.Ready = true
	if err = m.writeCopy(cp); err != nil {
		return nil, err
	}
	return cp, nil
}

func checkLeftovers(copies []*Copy, machines []virtax.Machine, disks []virtax.Disk) error {
	want := map[string]bool{}
	for _, cp := range copies {
		for _, cm := range cp.Machines {
			want[cp.MachineTag(cm.Role)] = true
		}
	}
	for _, vm := range machines {
		if tag := vm.CopyTag(); want[tag] {
			return errs.Preflightf("leftover Virtax machine %s (%s) already carries label %s=%s; remove it before forking", vm.ID, vm.Name, virtax.CopyLabel, tag)
		}
	}
	for _, d := range disks {
		if tag := d.CopyTag(); want[tag] {
			return errs.Preflightf("leftover Virtax disk %s (%s) already carries label %s=%s; remove it before forking", d.ID, d.Name, virtax.CopyLabel, tag)
		}
	}
	return nil
}

// freeze pauses all source VMs in parallel, captures a Virtax Point per VM, and
// unconditionally resumes every VM even on error, timeout, or Ctrl-C.
func (m *Manager) freeze(ctx context.Context, sources []sourceVM, res *ForkResult) ([]string, error) {
	points := make([]string, len(sources))
	if err := ctx.Err(); err != nil {
		return points, err
	}
	by := time.Now().Add(freezeTimeout)
	c := m.Client.WithCreateDeadline(by)
	began := m.now()
	res.TakenAt = began.UTC()

	work, cancel := context.WithDeadline(ctx, by)
	defer cancel()

	err := inParallel(len(sources), func(i int) error {
		id := sources[i].instance
		if perr := c.PauseMachine(work, id); perr != nil {
			return fmt.Errorf("pause %s (%s): %w (verify `vx machine get %s` and resume if paused)", sources[i].role, id, perr, id)
		}
		return nil
	})
	if err == nil && ctx.Err() == nil {
		suffix := randomHex(4)
		err = inParallel(len(sources), func(i int) error {
			var cerr error
			points[i], cerr = c.StartCapture(work, sources[i].instance, "vx-ramify-"+sources[i].role+"-"+suffix)
			return cerr
		})
	}
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		err = fmt.Errorf("pausing and capturing exceeded %s: %w", freezeTimeout, err)
	}

	var mu sync.Mutex
	rerr := inParallel(len(sources), func(i int) error {
		if r := m.resume(ctx, c, sources[i]); r != nil {
			return r
		}
		mu.Lock()
		res.PausedMs[sources[i].role] = m.now().Sub(began).Milliseconds()
		mu.Unlock()
		return nil
	})
	return points, errors.Join(err, rerr, ctx.Err())
}

func (m *Manager) resume(ctx context.Context, c virtax.Cluster, s sourceVM) error {
	clean, cancel := virtax.CleanupContext(ctx)
	defer cancel()
	var err error
	for try := range resumeTries {
		if try > 0 {
			_ = m.sleep(clean, time.Second)
		}
		if err = c.ResumeMachine(clean, s.instance); err == nil {
			return nil
		}
		list, lerr := c.Machines(clean)
		if lerr == nil && slices.ContainsFunc(list, func(v virtax.Machine) bool {
			return v.ID == s.instance && v.Phase == virtax.PhaseRunning
		}) {
			return nil
		}
	}
	return fmt.Errorf("machine %s (%s) may still be paused: run `vx machine resume %s`: %w", s.role, s.instance, s.instance, err)
}

func (m *Manager) waitAgent(ctx context.Context, id string) error {
	deadline := m.now().Add(waitAgentTimeout)
	for {
		if err := m.Client.Ping(ctx, id); err == nil {
			return nil
		} else if ctx.Err() != nil {
			return ctx.Err()
		}
		if !m.now().Before(deadline) {
			return fmt.Errorf("guest agent in %s did not answer within %s", id, waitAgentTimeout)
		}
		if err := m.sleep(ctx, waitAgentInterval); err != nil {
			return err
		}
	}
}

func addrString(a netip.Addr) string {
	if !a.IsValid() {
		return ""
	}
	return a.String()
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
