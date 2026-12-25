// Package virtax drives a Virtax cluster through its CLI (vx).
// Zero config files are required: vx uses VIRTAX_API / VIRTAX_API_KEY
// or its active signed-in session.
package virtax

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/wellavelino/vx-ramify/internal/run"
)

// CopyLabel marks every Virtax machine and boot disk created by vx-ramify
// with "<copy>.<role>". Destroy refuses to delete anything whose recorded ID
// and label do not both match.
const CopyLabel = "vx-ramify-copy"

// NetDevice is the primary Virtax network interface inside guests.
const NetDevice = "eth0"

// Machine phases reported by Virtax.
const (
	PhaseRunning = "running"
	PhaseStopped = "stopped"
	PhasePaused  = "paused"
)

// ErrNotFound reports a missing Virtax resource (machine, disk, network, point).
var ErrNotFound = errors.New("not found")

const exitNotFound = 3

// Device describes one virtual device attached to a Virtax machine.
type Device struct {
	Kind    string   `json:"kind"`
	Name    string   `json:"name"`
	Network string   `json:"network"`
	Address string   `json:"address"`
	Names   []string `json:"names"`
}

// Machine is a Virtax machine as reported by `vx machine list --json`.
type Machine struct {
	ID     string            `json:"id"`
	Name   string            `json:"name"`
	Phase  string            `json:"phase"`
	Labels map[string]string `json:"labels"`
	Shape  struct {
		Devices []Device `json:"devices"`
	} `json:"shape"`
}

// Address returns the machine's IPv4/IPv6 address on eth0 (or the first net device).
func (m Machine) Address() netip.Addr {
	for _, d := range m.Shape.Devices {
		if d.Kind == "net" && d.Name == NetDevice {
			a, _ := netip.ParseAddr(d.Address)
			return a
		}
	}
	for _, d := range m.Shape.Devices {
		if d.Kind == "net" && d.Address != "" {
			a, _ := netip.ParseAddr(d.Address)
			return a
		}
	}
	return netip.Addr{}
}

// NetworkID returns the Virtax network ID attached to eth0 (or the first net device).
func (m Machine) NetworkID() string {
	for _, d := range m.Shape.Devices {
		if d.Kind == "net" && d.Name == NetDevice {
			return d.Network
		}
	}
	for _, d := range m.Shape.Devices {
		if d.Kind == "net" && d.Network != "" {
			return d.Network
		}
	}
	return ""
}

// Role returns the DNS alias other machines use to reach m on its network,
// preferring explicit Virtax `names` aliases and falling back to m.Name or m.ID.
func (m Machine) Role() string {
	for _, d := range m.Shape.Devices {
		if d.Kind == "net" && d.Name == NetDevice && len(d.Names) > 0 && d.Names[0] != "" {
			return d.Names[0]
		}
	}
	if m.Name != "" {
		return m.Name
	}
	return m.ID
}

// CopyTag returns the vx-ramify-copy label value, or "".
func (m Machine) CopyTag() string { return m.Labels[CopyLabel] }

// Disk is a Virtax disk as reported by `vx disk list --json`.
type Disk struct {
	ID     string            `json:"id"`
	Name   string            `json:"name"`
	Labels map[string]string `json:"labels"`
}

// CopyTag returns the vx-ramify-copy label value, or "".
func (d Disk) CopyTag() string { return d.Labels[CopyLabel] }

// CopySpec describes a forked machine to start from a Point.
type CopySpec struct {
	Name    string // machine hostname in Virtax
	Tag     string // value of CopyLabel ("<copy>.<role>")
	KnownAs string // DNS name on the copy's isolated network
	Disk    string // copied boot disk ID
	Network string // copy's isolated network ID
}

// Cluster abstracts Virtax cluster operations so vx-ramify can target the vx CLI
// today and swap in a native Virtax HTTP/gRPC SDK or alternative hypervisor
// backend without changing orchestration, MCP, or CLI layers.
type Cluster interface {
	Machines(ctx context.Context) ([]Machine, error)
	Disks(ctx context.Context) ([]Disk, error)
	PauseMachine(ctx context.Context, id string) error
	ResumeMachine(ctx context.Context, id string) error
	StartCapture(ctx context.Context, id, name string) (string, error)
	WaitPoint(ctx context.Context, point string) error
	RemovePoint(ctx context.Context, point string) error
	BootDisk(ctx context.Context, point string) (string, error)
	CopyDisk(ctx context.Context, disk, name, tag string) (string, error)
	RemoveDisk(ctx context.Context, id string) error
	CreateNetwork(ctx context.Context, name string) (string, error)
	RemoveNetwork(ctx context.Context, id string) error
	StartCopy(ctx context.Context, point string, spec CopySpec) (string, error)
	DeleteMachine(ctx context.Context, id string) error
	OpenEgress(ctx context.Context, id string) error
	CloseEgress(ctx context.Context, id string) error
	Ping(ctx context.Context, id string) error
	Exec(ctx context.Context, id string, stdin io.Reader, stdout io.Writer, argv ...string) error
	ExecWithLog(ctx context.Context, id string, stdin io.Reader, stdout, stderr io.Writer, argv ...string) error
	TunnelWithLog(ctx context.Context, id string, port, listen int, log io.Writer) error
	WithCreateDeadline(by time.Time) Cluster
}

var _ Cluster = (*Client)(nil)

// Client invokes vx against the active Virtax cluster.
type Client struct {
	Runner run.Runner
	Log    io.Writer
	// CreateBy caps create/capture commands when set earlier than createTimeout.
	CreateBy time.Time
}

// WithCreateDeadline returns a shallow copy of Client whose create/capture calls
// respect by and silence stderr (used during stop-the-world freeze).
func (c *Client) WithCreateDeadline(by time.Time) Cluster {
	return &Client{Runner: c.Runner, CreateBy: by}
}

func (c *Client) vx(ctx context.Context, stdout io.Writer, args ...string) error {
	err := c.Runner.Run(ctx, run.Cmd{
		Name:     "vx",
		Args:     args,
		Stdout:   stdout,
		Stderr:   c.Log,
		OwnGroup: true,
	})
	if err == nil {
		return nil
	}
	what := "vx " + args[0]
	if len(args) > 1 {
		what += " " + args[1]
	}
	var ee *run.ExitError
	if errors.As(err, &ee) && ee.Code == exitNotFound {
		return fmt.Errorf("%s: %w: %w", what, ErrNotFound, err)
	}
	return fmt.Errorf("%s: %w", what, err)
}

func (c *Client) query(ctx context.Context, v any, args ...string) error {
	i := slices.Index(args, "--")
	if i < 0 {
		i = len(args)
	}
	var out bytes.Buffer
	if err := c.vx(ctx, &out, slices.Insert(slices.Clone(args), i, "--json")...); err != nil {
		return err
	}
	if err := json.Unmarshal(out.Bytes(), v); err != nil {
		return fmt.Errorf("vx %s %s: invalid JSON: %w", args[0], args[1], err)
	}
	return nil
}

const createTimeout = 2 * time.Minute

func (c *Client) create(ctx context.Context, args ...string) (string, error) {
	var made struct {
		ID string `json:"id"`
	}
	by := time.Now().Add(createTimeout)
	if !c.CreateBy.IsZero() && c.CreateBy.Before(by) {
		by = c.CreateBy
	}
	ctx, cancel := context.WithDeadline(context.WithoutCancel(ctx), by)
	defer cancel()
	if err := c.query(ctx, &made, args...); err != nil {
		return "", err
	}
	if made.ID == "" {
		return "", fmt.Errorf("vx %s %s returned no id", args[0], args[1])
	}
	return made.ID, nil
}

// CleanupContext outlives a canceled context so cleanup can resume VMs or remove
// half-created resources.
func CleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
}

// Machines lists all machines in the cluster in a single API call.
func (c *Client) Machines(ctx context.Context) ([]Machine, error) {
	var out struct {
		Machines []Machine `json:"machines"`
	}
	if err := c.query(ctx, &out, "machine", "list"); err != nil {
		return nil, err
	}
	return out.Machines, nil
}

// Disks lists all disks in the cluster in a single API call.
func (c *Client) Disks(ctx context.Context) ([]Disk, error) {
	var out struct {
		Disks []Disk `json:"disks"`
	}
	if err := c.query(ctx, &out, "disk", "list"); err != nil {
		return nil, err
	}
	return out.Disks, nil
}

// PauseMachine pauses machine id's vCPUs while retaining memory.
func (c *Client) PauseMachine(ctx context.Context, id string) error {
	return c.vx(ctx, io.Discard, "machine", "pause", id, "--wait")
}

// ResumeMachine resumes a paused machine.
func (c *Client) ResumeMachine(ctx context.Context, id string) error {
	return c.vx(ctx, io.Discard, "machine", "resume", id, "--wait")
}

// StartCapture captures a Virtax Point (RAM + disks) of a paused or running machine.
func (c *Client) StartCapture(ctx context.Context, id, name string) (string, error) {
	point, err := c.create(ctx, "machine", "capture", id, "--name", name)
	if err != nil {
		return "", fmt.Errorf("%w (if `vx point list` shows %s, remove it)", err, name)
	}
	return point, nil
}

// WaitPoint waits until a machine can be booted from point.
func (c *Client) WaitPoint(ctx context.Context, point string) error {
	return c.vx(ctx, io.Discard, "point", "wait", point)
}

// RemovePoint deletes point. Copies already started from it keep running.
func (c *Client) RemovePoint(ctx context.Context, point string) error {
	return ignoreNotFound(c.vx(ctx, io.Discard, "point", "remove", point))
}

// BootDisk returns the boot disk ID referenced by point.
func (c *Client) BootDisk(ctx context.Context, point string) (string, error) {
	var p struct {
		Disks []struct {
			Name string `json:"name"`
			Disk string `json:"disk"`
		} `json:"disks"`
	}
	if err := c.query(ctx, &p, "point", "get", point); err != nil {
		return "", err
	}
	if len(p.Disks) != 1 || p.Disks[0].Name != "boot" || p.Disks[0].Disk == "" {
		return "", fmt.Errorf("point %s has %d disks: only single-boot-disk machines can be forked", point, len(p.Disks))
	}
	return p.Disks[0].Disk, nil
}

// CopyDisk creates a CoW clone of disk labeled for a forked machine.
func (c *Client) CopyDisk(ctx context.Context, disk, name, tag string) (string, error) {
	id, err := c.create(ctx, "disk", "copy", disk, "--name", name+"-boot", "--label", CopyLabel+"="+tag)
	if err != nil {
		return "", err
	}
	if err := c.vx(ctx, io.Discard, "disk", "wait", id); err != nil {
		clean, cancel := CleanupContext(ctx)
		defer cancel()
		return "", errors.Join(err, c.RemoveDisk(clean, id))
	}
	return id, nil
}

// RemoveDisk deletes an unused disk.
func (c *Client) RemoveDisk(ctx context.Context, id string) error {
	return ignoreNotFound(c.vx(ctx, io.Discard, "disk", "remove", id))
}

// CreateNetwork creates an isolated Virtax network for a copy.
func (c *Client) CreateNetwork(ctx context.Context, name string) (string, error) {
	return c.create(ctx, "network", "create", "--name", name)
}

// RemoveNetwork deletes an empty Virtax network.
func (c *Client) RemoveNetwork(ctx context.Context, id string) error {
	return ignoreNotFound(c.vx(ctx, io.Discard, "network", "remove", id))
}

// StartCopy boots a forked machine from point onto spec.Network with egress sealed.
func (c *Client) StartCopy(ctx context.Context, point string, spec CopySpec) (string, error) {
	return c.create(ctx, "machine", "create", spec.Disk,
		"--point", point,
		"--name", spec.Name,
		"--label", CopyLabel+"="+spec.Tag,
		"--net", NetDevice+"="+spec.Network,
		"--known-as", NetDevice+"="+spec.KnownAs,
		"--egress", NetDevice+"=none")
}

// StopMachine force-stops machine id and waits.
func (c *Client) StopMachine(ctx context.Context, id string) error {
	return c.vx(ctx, io.Discard, "machine", "stop", id, "--force", "--wait")
}

// DeleteMachine stops and removes machine id along with its boot disk.
func (c *Client) DeleteMachine(ctx context.Context, id string) error {
	stopErr := c.StopMachine(ctx, id)
	err := ignoreNotFound(c.vx(ctx, io.Discard, "machine", "remove", id, "--disks", "boot"))
	if err != nil {
		return errors.Join(err, stopErr)
	}
	return nil
}

// OpenEgress enables outbound internet access on machine id.
func (c *Client) OpenEgress(ctx context.Context, id string) error {
	return c.vx(ctx, io.Discard, "machine", "egress", id, NetDevice, "--all")
}

// CloseEgress seals outbound internet access on machine id.
func (c *Client) CloseEgress(ctx context.Context, id string) error {
	return c.vx(ctx, io.Discard, "machine", "egress", id, NetDevice, "--none")
}

// Tunnel forwards local port listen (0 = ephemeral) to guest port on machine id.
func (c *Client) Tunnel(ctx context.Context, id string, port, listen int) error {
	return c.TunnelWithLog(ctx, id, port, listen, c.Log)
}

// TunnelWithLog forwards local port listen to guest port, streaming tunnel output to log.
func (c *Client) TunnelWithLog(ctx context.Context, id string, port, listen int, log io.Writer) error {
	return (&Client{Runner: c.Runner, Log: log}).vx(ctx, log, "machine", "tunnel", id, strconv.Itoa(port), "--listen", strconv.Itoa(listen))
}

// Exec runs argv inside machine id as root, writing stderr to c.Log.
func (c *Client) Exec(ctx context.Context, id string, stdin io.Reader, stdout io.Writer, argv ...string) error {
	return c.ExecWithLog(ctx, id, stdin, stdout, c.Log, argv...)
}

// ExecWithLog runs argv inside machine id as root with an explicit stderr writer.
func (c *Client) ExecWithLog(ctx context.Context, id string, stdin io.Reader, stdout, stderr io.Writer, argv ...string) error {
	args := []string{"machine", "exec", id, "--no-terminal"}
	if stdin != nil {
		args = append(args, "--input")
	}
	args = append(append(args, "--"), argv...)
	err := c.Runner.Run(ctx, run.Cmd{
		Name:   "vx",
		Args:   args,
		Stdin:  stdin,
		Stdout: stdout,
		Stderr: stderr,
	})
	if err = run.MarkGuest(err); err != nil {
		return fmt.Errorf("vx machine exec in %s: %w", id, err)
	}
	return nil
}

// Ping checks whether the guest agent inside machine id answers.
func (c *Client) Ping(ctx context.Context, id string) error {
	args := []string{"machine", "exec", id, "--no-terminal", "--", "true"}
	err := c.Runner.Run(ctx, run.Cmd{Name: "vx", Args: args})
	if err = run.MarkGuest(err); err != nil {
		return fmt.Errorf("vx machine exec in %s: %w", id, err)
	}
	return nil
}

// SelectMachines resolves running Virtax machines from explicit --machine names/IDs,
// a --network ID, or a --label key=value selector.
func SelectMachines(all []Machine, machines []string, network, label string) ([]Machine, error) {
	var modes int
	if len(machines) > 0 {
		modes++
	}
	if network != "" {
		modes++
	}
	if label != "" {
		modes++
	}
	if modes == 0 {
		return nil, errors.New("specify at least one selector: --machine, --network, or --label")
	}
	if modes > 1 {
		return nil, errors.New("use only one of --machine, --network, or --label")
	}

	if len(machines) > 0 {
		var out []Machine
		seen := map[string]bool{}
		for _, want := range machines {
			var matches []Machine
			for _, m := range all {
				if m.ID == want || m.Name == want {
					matches = append(matches, m)
				}
			}
			if len(matches) == 0 {
				return nil, fmt.Errorf("machine %q not found in Virtax cluster", want)
			}
			if len(matches) > 1 {
				return nil, fmt.Errorf("machine name %q matches %d machines; pass its machine ID instead", want, len(matches))
			}
			m := matches[0]
			if seen[m.ID] {
				return nil, fmt.Errorf("machine %q specified twice", want)
			}
			if m.Phase != PhaseRunning {
				return nil, fmt.Errorf("machine %s (%s) is %s, not running", m.Name, m.ID, m.Phase)
			}
			seen[m.ID] = true
			out = append(out, m)
		}
		return out, nil
	}

	if network != "" {
		var out []Machine
		for _, m := range all {
			if m.Phase == PhaseRunning && m.NetworkID() == network {
				out = append(out, m)
			}
		}
		if len(out) == 0 {
			return nil, fmt.Errorf("no running machines found on network %q", network)
		}
		slices.SortFunc(out, func(a, b Machine) int { return strings.Compare(a.Name, b.Name) })
		return out, nil
	}

	k, v, ok := strings.Cut(label, "=")
	if !ok || k == "" {
		return nil, fmt.Errorf("--label %q must be key=value", label)
	}
	var out []Machine
	for _, m := range all {
		if m.Phase == PhaseRunning {
			if val, exists := m.Labels[k]; exists && val == v {
				out = append(out, m)
			}
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no running machines found with label %s=%s", k, v)
	}
	slices.SortFunc(out, func(a, b Machine) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

func ignoreNotFound(err error) error {
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}
