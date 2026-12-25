// Package fork implements coordinated multi-VM live-memory forking, branching,
// TCP connection preservation, state diffing, and delta-debugged fix extraction
// on top of Virtax.
package fork

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/wellavelino/vx-ramify/internal/errs"
)

const (
	copiesDir = "copies"
	locksDir  = ".locks"
)

// DefaultStateDir returns the XDG-compliant state directory for vx-ramify.
func DefaultStateDir() string {
	if v := strings.TrimSpace(os.Getenv("VX_RAMIFY_STATE_DIR")); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); v != "" {
		return filepath.Join(v, "vx-ramify")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ".vx-ramify-state"
	}
	return filepath.Join(home, ".local", "state", "vx-ramify")
}

// ValidName checks whether name is safe for Virtax machine/network names and state files.
func ValidName(name string) error {
	if len(name) == 0 || len(name) > 48 {
		return fmt.Errorf("name %q must be 1 to 48 characters", name)
	}
	for i, r := range name {
		ok := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || (r == '-' && i > 0 && i < len(name)-1)
		if !ok {
			return fmt.Errorf("name %q must use only lowercase letters, digits and inner hyphens", name)
		}
	}
	return nil
}

// Copy represents one isolated multi-VM live copy (forked from originals or
// branched from another copy).
type Copy struct {
	Name        string          `json:"name"`
	Parent      string          `json:"parent,omitempty"` // parent copy name if created via branch
	Network     string          `json:"network"`          // isolated Virtax network ID
	CreatedAt   time.Time       `json:"created_at"`
	TakenAt     time.Time       `json:"taken_at"`
	Machines    []CopyMachine   `json:"machines"`
	Originals   []OriginMachine `json:"originals"`
	Connections int             `json:"connections"`
	Points      []string        `json:"points,omitempty"` // retained only while fork is in flight or failed cleanup
	Ready       bool            `json:"ready"`
	Ledger      []LedgerEntry   `json:"ledger,omitempty"`
}

// ID uniquely identifies this copy generation even if the name is later reused.
func (c *Copy) ID() string { return c.CreatedAt.Format(time.RFC3339Nano) }

// MachineName returns the Virtax hostname for role in this copy.
func (c *Copy) MachineName(role string) string { return c.Name + "-" + role }

// MachineTag returns the vx-ramify-copy label value ("<copy>.<role>").
func (c *Copy) MachineTag(role string) string { return c.Name + "." + role }

// NetworkName returns the Virtax network name for this copy.
func (c *Copy) NetworkName() string { return "vx-ramify-" + c.Name }

// CopyMachine records one VM inside a Copy.
type CopyMachine struct {
	Role     string   `json:"role"`
	Instance string   `json:"instance"`
	Address  string   `json:"address,omitempty"`
	Aliases  []string `json:"aliases,omitempty"` // historical IPv4s carried across fork/branch generations
	Internet bool     `json:"internet,omitempty"`
}

// KnownAddrs returns all IPv4 addresses sockets inside this VM may be bound to
// (its current eth0 address plus any historical aliases from parent generations).
func (cm CopyMachine) KnownAddrs(current netip.Addr) []netip.Addr {
	var out []netip.Addr
	add := func(a netip.Addr) {
		if a.Is4() && !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	add(current)
	if a, err := netip.ParseAddr(cm.Address); err == nil {
		add(a)
	}
	for _, s := range cm.Aliases {
		if a, err := netip.ParseAddr(s); err == nil {
			add(a)
		}
	}
	return out
}

// OriginMachine records the production Virtax VM that a CopyMachine originated from.
type OriginMachine struct {
	Role     string `json:"role"`
	Instance string `json:"instance"`
	Name     string `json:"name"`
	Address  string `json:"address,omitempty"`
}

// LedgerEntry records one command executed against a machine in a Copy.
type LedgerEntry struct {
	Seq        int       `json:"seq"`
	Timestamp  time.Time `json:"timestamp"`
	Role       string    `json:"role"`
	Argv       []string  `json:"argv"`
	ExitCode   int       `json:"exit_code"`
	DurationMs int64     `json:"duration_ms"`
}

// CommandString renders the entry's argv for display.
func (e LedgerEntry) CommandString() string {
	return strings.Join(e.Argv, " ")
}

func (m *Manager) copyPath(name string) string {
	return filepath.Join(m.StateDir, copiesDir, name+".json")
}

func (m *Manager) lockCopy(name string) (unlock func(), err error) {
	return m.acquireCopyLock(context.Background(), name, false)
}

// lockCopyWait acquires copy name's exclusive flock, polling briefly until
// available or ctx is canceled. Used for serializing concurrent ledger appends
// and concurrent branches off the same parent copy.
func (m *Manager) lockCopyWait(ctx context.Context, name string) (unlock func(), err error) {
	return m.acquireCopyLock(ctx, name, true)
}

func (m *Manager) acquireCopyLock(ctx context.Context, name string, wait bool) (unlock func(), err error) {
	if err := ValidName(name); err != nil {
		return nil, &errs.Error{Kind: errs.Refused, Err: err}
	}
	dir := filepath.Join(m.StateDir, locksDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, errs.Preflightf("create lock dir %s: %v", dir, err)
	}
	path := filepath.Join(dir, "copy."+name+".lock")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, errs.Preflightf("open lock %s: %v", path, err)
	}
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return func() { _ = f.Close() }, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			f.Close()
			return nil, errs.Preflightf("flock %s: %v", path, err)
		}
		if !wait {
			f.Close()
			return nil, errs.Refusedf("copy %s is busy: another vx-ramify command holds %s", name, path)
		}
		if serr := m.sleep(ctx, 10*time.Millisecond); serr != nil {
			f.Close()
			return nil, serr
		}
	}
}

func (m *Manager) writeCopy(c *Copy) error {
	dir := filepath.Join(m.StateDir, copiesDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	dst := m.copyPath(c.Name)
	tmp, err := os.CreateTemp(dir, "."+c.Name+".*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, dst)
}

func (m *Manager) readCopy(name string) (*Copy, error) {
	b, err := os.ReadFile(m.copyPath(name))
	if err != nil {
		return nil, err
	}
	var c Copy
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", m.copyPath(name), err)
	}
	return &c, nil
}

// Show returns the persisted metadata for copy name.
func (m *Manager) Show(name string) (*Copy, error) {
	if err := ValidName(name); err != nil {
		return nil, &errs.Error{Kind: errs.Refused, Err: err}
	}
	c, err := m.readCopy(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errs.Refusedf("copy %q not found in %s", name, filepath.Join(m.StateDir, copiesDir))
	}
	return c, err
}

// ID returns the generation ID of copy name, or "" if it does not exist.
func (m *Manager) ID(name string) (string, error) {
	c, err := m.readCopy(name)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return c.ID(), nil
}

// List returns all recorded copies sorted by name.
func (m *Manager) List() ([]*Copy, error) {
	files, err := os.ReadDir(filepath.Join(m.StateDir, copiesDir))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return []*Copy{}, nil
		}
		return nil, err
	}
	out := []*Copy{}
	for _, f := range files {
		if f.IsDir() || strings.HasPrefix(f.Name(), ".") {
			continue
		}
		name, ok := strings.CutSuffix(f.Name(), ".json")
		if !ok {
			continue
		}
		c, err := m.readCopy(name)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return nil, err
		default:
			out = append(out, c)
		}
	}
	slices.SortFunc(out, func(a, b *Copy) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// Held returns the subset of names that already exist as recorded copies.
func (m *Manager) Held(names []string) ([]string, error) {
	copies, err := m.List()
	if err != nil {
		return nil, err
	}
	var held []string
	for _, c := range copies {
		if slices.Contains(names, c.Name) {
			held = append(held, c.Name)
		}
	}
	return held, nil
}
