package fork

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"time"

	"github.com/wellavelino/vx-ramify/internal/errs"
	"github.com/wellavelino/vx-ramify/internal/run"
	"github.com/wellavelino/vx-ramify/internal/virtax"
)

// Destroy removes one or more copies (their machines, boot disks, temporary
// points, and isolated networks) without touching the original machines.
func (m *Manager) Destroy(ctx context.Context, names []string) (*DestroyResult, error) {
	res := &DestroyResult{Destroyed: []string{}}
	if len(names) == 0 || repeated(names) != "" {
		return res, errs.Refusedf("specify one or more distinct copy names to destroy")
	}
	copies := make([]*Copy, len(names))
	for i, name := range names {
		unlock, err := m.lockCopy(name)
		if err != nil {
			return res, err
		}
		defer unlock()
		cp, err := m.Show(name)
		if err != nil {
			return res, err
		}
		copies[i] = cp
	}
	derrs := make([]error, len(copies))
	_ = inParallel(len(copies), func(i int) error {
		derrs[i] = m.destroyCopy(ctx, copies[i])
		return nil
	})
	var all []error
	for i, cp := range copies {
		if derrs[i] != nil {
			all = append(all, fmt.Errorf("destroy %s: %w", cp.Name, derrs[i]))
		} else {
			res.Destroyed = append(res.Destroyed, cp.Name)
		}
	}
	return res, errors.Join(all...)
}

func (m *Manager) destroyCopy(ctx context.Context, cp *Copy) error {
	list, err := m.Client.Machines(ctx)
	if err != nil {
		return err
	}
	byID := map[string]virtax.Machine{}
	for _, vm := range list {
		byID[vm.ID] = vm
	}

	var all []error
	merrs := make([]error, len(cp.Machines))
	_ = inParallel(len(cp.Machines), func(i int) error {
		cm := cp.Machines[i]
		if cm.Instance == "" {
			return nil
		}
		vm, exists := byID[cm.Instance]
		if !exists {
			return nil
		}
		wantTag := cp.MachineTag(cm.Role)
		if vm.CopyTag() != wantTag {
			merrs[i] = fmt.Errorf("refusing to delete machine %s: label %s=%q, want %q", cm.Instance, virtax.CopyLabel, vm.CopyTag(), wantTag)
			return nil
		}
		merrs[i] = m.Client.DeleteMachine(ctx, cm.Instance)
		return nil
	})
	all = append(all, merrs...)

	disks, derr := m.Client.Disks(ctx)
	if derr != nil {
		all = append(all, fmt.Errorf("list disks for cleanup: %w", derr))
	} else {
		wantTags := map[string]bool{}
		for _, cm := range cp.Machines {
			wantTags[cp.MachineTag(cm.Role)] = true
		}
		for _, d := range disks {
			if wantTags[d.CopyTag()] {
				all = append(all, m.Client.RemoveDisk(ctx, d.ID))
			}
		}
	}

	if len(cp.Points) > 0 {
		perrs := make([]error, len(cp.Points))
		_ = inParallel(len(cp.Points), func(i int) error {
			perrs[i] = m.Client.RemovePoint(ctx, cp.Points[i])
			return nil
		})
		all = append(all, perrs...)
	}

	if cp.Network != "" && errors.Join(all...) == nil {
		all = append(all, m.Client.RemoveNetwork(ctx, cp.Network))
	}

	if err := errors.Join(all...); err != nil {
		return err
	}
	if err := os.Remove(m.copyPath(cp.Name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (m *Manager) copyMachine(copyName, role string) (*Copy, CopyMachine, error) {
	cp, err := m.Show(copyName)
	if err != nil {
		return nil, CopyMachine{}, err
	}
	if !cp.Ready {
		return nil, CopyMachine{}, errs.Refusedf("copy %q is not ready", copyName)
	}
	for _, cm := range cp.Machines {
		if cm.Role == role {
			return cp, cm, nil
		}
	}
	return nil, CopyMachine{}, errs.Refusedf("copy %q has no machine %q", copyName, role)
}

// Exec runs argv as root inside role's VM in copyName and appends the command
// to the copy's Ledger (for diff, extract-fix, and apply).
func (m *Manager) Exec(ctx context.Context, copyName, role string, stdin io.Reader, stdout, stderr io.Writer, argv ...string) error {
	return m.exec(ctx, copyName, role, true, stdin, stdout, stderr, argv...)
}

// ExecRaw runs argv inside role's VM without recording it in the copy's Ledger
// (used for internal read-only probes such as diff and ddmin replay).
func (m *Manager) ExecRaw(ctx context.Context, copyName, role string, stdin io.Reader, stdout, stderr io.Writer, argv ...string) error {
	return m.exec(ctx, copyName, role, false, stdin, stdout, stderr, argv...)
}

func (m *Manager) exec(ctx context.Context, copyName, role string, record bool, stdin io.Reader, stdout, stderr io.Writer, argv ...string) error {
	_, cm, err := m.copyMachine(copyName, role)
	if err != nil {
		return err
	}
	started := m.now()
	err = m.Client.ExecWithLog(ctx, cm.Instance, stdin, stdout, stderr, argv...)
	if record {
		code := 0
		var ee *run.ExitError
		if errors.As(err, &ee) {
			code = ee.Code
		} else if err != nil {
			code = 1
		}
		if lerr := m.appendLedger(ctx, copyName, LedgerEntry{
			Timestamp:  started.UTC(),
			Role:       role,
			Argv:       slices.Clone(argv),
			ExitCode:   code,
			DurationMs: m.now().Sub(started).Milliseconds(),
		}); lerr != nil {
			m.logf("warning: failed to record ledger entry for %s: %v", copyName, lerr)
		}
	}
	return err
}

func (m *Manager) appendLedger(ctx context.Context, copyName string, entry LedgerEntry) error {
	lockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	unlock, err := m.lockCopyWait(lockCtx, copyName)
	if err != nil {
		return err
	}
	defer unlock()
	cp, err := m.readCopy(copyName)
	if err != nil {
		return err
	}
	entry.Seq = len(cp.Ledger) + 1
	cp.Ledger = append(cp.Ledger, entry)
	return m.writeCopy(cp)
}

// Tunnel forwards local port listen (0 = ephemeral) to port on role's VM in copyName.
func (m *Manager) Tunnel(ctx context.Context, copyName, role string, port, listen int, log io.Writer) error {
	_, cm, err := m.copyMachine(copyName, role)
	if err != nil {
		return err
	}
	return m.Client.TunnelWithLog(ctx, cm.Instance, port, listen, log)
}

// OpenEgress enables outbound internet access on every VM of copyName.
func (m *Manager) OpenEgress(ctx context.Context, copyName string) error {
	unlock, err := m.lockCopy(copyName)
	if err != nil {
		return err
	}
	defer unlock()
	cp, err := m.Show(copyName)
	if err != nil {
		return err
	}
	if !cp.Ready {
		return errs.Refusedf("copy %q is not ready", copyName)
	}
	if err := inParallel(len(cp.Machines), func(i int) error {
		return m.Client.OpenEgress(ctx, cp.Machines[i].Instance)
	}); err != nil {
		return err
	}
	for i := range cp.Machines {
		cp.Machines[i].Internet = true
	}
	return m.writeCopy(cp)
}
