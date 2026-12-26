package fork

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wellavelino/vx-ramify/internal/run"
	"github.com/wellavelino/vx-ramify/internal/virtax"
)

// fakeCluster simulates a Virtax cluster in memory for full Fork/Branch/Exec/Diff/ExtractFix/Apply tests.
type fakeCluster struct {
	mu          sync.Mutex
	seq         int
	machines    map[string]virtax.Machine
	disks       map[string]virtax.Disk
	points      map[string]string // pointID -> bootDiskID
	networks    map[string]string // netID -> name
	paused      map[string]bool
	pauseCount  map[string]int
	execHistory []string
	failPauseOn string
	nextOctet   byte
	onExec      func(vmID string, argv []string, stdin string, stdout io.Writer) error
}

func newFakeCluster() *fakeCluster {
	fc := &fakeCluster{
		machines:   map[string]virtax.Machine{},
		disks:      map[string]virtax.Disk{},
		points:     map[string]string{},
		networks:   map[string]string{"net_orig": "prod"},
		paused:     map[string]bool{},
		pauseCount: map[string]int{},
		nextOctet:  10,
	}
	fc.addMachine("m_app", "app", "net_orig", "10.64.0.2", "app", nil)
	fc.addMachine("m_db", "db", "net_orig", "10.64.0.3", "db", nil)
	return fc
}

func (fc *fakeCluster) addMachine(id, name, netID, ip, knownAs string, labels map[string]string) {
	var m virtax.Machine
	m.ID = id
	m.Name = name
	m.Phase = virtax.PhaseRunning
	m.Labels = labels
	m.Shape.Devices = []virtax.Device{
		{Kind: "net", Name: "eth0", Network: netID, Address: ip, Names: []string{knownAs}},
	}
	fc.machines[id] = m
}

func (fc *fakeCluster) Run(ctx context.Context, c run.Cmd) error {
	if ctx.Err() != nil {
		return &run.CanceledError{Cmd: c.Name, Err: ctx.Err()}
	}
	if c.Name != "vx" {
		return fmt.Errorf("unexpected binary %q", c.Name)
	}
	args := slices.DeleteFunc(slices.Clone(c.Args), func(s string) bool { return s == "--json" })
	fc.mu.Lock()
	defer fc.mu.Unlock()

	switch {
	case args[0] == "machine" && args[1] == "list":
		var list []virtax.Machine
		for _, m := range fc.machines {
			list = append(list, m)
		}
		return json.NewEncoder(c.Stdout).Encode(map[string]any{"machines": list})

	case args[0] == "disk" && args[1] == "list":
		var list []virtax.Disk
		for _, d := range fc.disks {
			list = append(list, d)
		}
		return json.NewEncoder(c.Stdout).Encode(map[string]any{"disks": list})

	case args[0] == "network" && args[1] == "create":
		fc.seq++
		id := fmt.Sprintf("net_%d", fc.seq)
		fc.networks[id] = flagVal(args, "--name")
		return json.NewEncoder(c.Stdout).Encode(map[string]string{"id": id})

	case args[0] == "network" && args[1] == "remove":
		delete(fc.networks, args[2])
		return nil

	case args[0] == "machine" && args[1] == "pause":
		id := args[2]
		if fc.failPauseOn == id {
			return errors.New("pause failed")
		}
		fc.paused[id] = true
		fc.pauseCount[id]++
		m := fc.machines[id]
		m.Phase = virtax.PhasePaused
		fc.machines[id] = m
		return nil

	case args[0] == "machine" && args[1] == "resume":
		id := args[2]
		delete(fc.paused, id)
		m := fc.machines[id]
		m.Phase = virtax.PhaseRunning
		fc.machines[id] = m
		return nil

	case args[0] == "machine" && args[1] == "capture":
		fc.seq++
		pid := fmt.Sprintf("pt_%d", fc.seq)
		fc.points[pid] = fmt.Sprintf("d_boot_%d", fc.seq)
		return json.NewEncoder(c.Stdout).Encode(map[string]string{"id": pid})

	case args[0] == "point" && args[1] == "wait":
		return nil

	case args[0] == "point" && args[1] == "get":
		boot := fc.points[args[2]]
		return json.NewEncoder(c.Stdout).Encode(map[string]any{
			"disks": []map[string]string{{"name": "boot", "disk": boot}},
		})

	case args[0] == "point" && args[1] == "remove":
		delete(fc.points, args[2])
		return nil

	case args[0] == "disk" && args[1] == "copy":
		fc.seq++
		did := fmt.Sprintf("d_%d", fc.seq)
		k, v, _ := strings.Cut(flagVal(args, "--label"), "=")
		fc.disks[did] = virtax.Disk{ID: did, Name: flagVal(args, "--name"), Labels: map[string]string{k: v}}
		return json.NewEncoder(c.Stdout).Encode(map[string]string{"id": did})

	case args[0] == "disk" && args[1] == "wait":
		return nil

	case args[0] == "disk" && args[1] == "remove":
		delete(fc.disks, args[2])
		return nil

	case args[0] == "machine" && args[1] == "create":
		fc.seq++
		id := fmt.Sprintf("m_%d", fc.seq)
		_, netID, _ := strings.Cut(flagVal(args, "--net"), "=")
		_, knownAs, _ := strings.Cut(flagVal(args, "--known-as"), "=")
		k, v, _ := strings.Cut(flagVal(args, "--label"), "=")
		fc.nextOctet++
		ip := fmt.Sprintf("10.64.1.%d", fc.nextOctet)
		fc.addMachine(id, flagVal(args, "--name"), netID, ip, knownAs, map[string]string{k: v})
		return json.NewEncoder(c.Stdout).Encode(map[string]string{"id": id})

	case args[0] == "machine" && args[1] == "stop":
		return nil

	case args[0] == "machine" && args[1] == "remove":
		delete(fc.machines, args[2])
		return nil

	case args[0] == "machine" && args[1] == "exec":
		vmID := args[2]
		dash := slices.Index(args, "--")
		argv := args[dash+1:]
		var stdinBytes []byte
		if c.Stdin != nil {
			stdinBytes, _ = io.ReadAll(c.Stdin)
		}
		if len(argv) == 1 && argv[0] == "true" {
			return nil
		}
		// KeepConnections probe: report tools present and zero open sockets.
		if len(argv) >= 2 && argv[0] == "timeout" && bytes.Contains(stdinBytes, []byte("ip_local_reserved_ports")) {
			_, _ = io.WriteString(c.Stdout, "tools\nreserved \nrp_all 0\nrp_eth0 0\n")
			return nil
		}
		fc.execHistory = append(fc.execHistory, vmID+":"+strings.Join(argv, " "))
		if fc.onExec != nil {
			fn := fc.onExec
			fc.mu.Unlock()
			err := fn(vmID, argv, string(stdinBytes), c.Stdout)
			fc.mu.Lock()
			return err
		}
		return nil
	}
	return fmt.Errorf("unhandled vx args: %v", args)
}

func flagVal(args []string, name string) string {
	for i := 0; i < len(args)-1; i++ {
		if args[i] == name {
			return args[i+1]
		}
	}
	return ""
}

func TestForkBranchExtractFixAndApplyEndToEnd(t *testing.T) {
	fc := newFakeCluster()
	m := &Manager{
		StateDir: t.TempDir(),
		Client:   &virtax.Client{Runner: fc, Log: io.Discard},
		Now:      func() time.Time { return time.Date(2026, 12, 25, 16, 0, 0, 0, time.UTC) },
		Sleep:    func(context.Context, time.Duration) error { return nil },
	}

	// 1. Fork two copies (base + work) from originals via --network.
	res, err := m.Fork(context.Background(), ForkSelector{Network: "net_orig"}, []string{"base", "work"})
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}
	if len(res.Copies) != 2 || len(fc.paused) != 0 {
		t.Fatalf("unexpected fork result: copies=%d paused=%v", len(res.Copies), fc.paused)
	}

	// 2. Branch "work" -> "exp" (zero pauses on originals m_app/m_db!).
	bres, err := m.Branch(context.Background(), "work", []string{"exp"})
	if err != nil {
		t.Fatalf("Branch: %v", err)
	}
	if bres.Parent != "work" || len(bres.Copies[0].Originals) != 2 || bres.Copies[0].Originals[0].Instance != "m_app" {
		t.Fatalf("Branch originals not preserved: %+v", bres.Copies[0].Originals)
	}

	// 3. Simulate an AI agent running 5 commands in "exp", where only #4 actually fixes the bug.
	cmds := [][]string{
		{"ps", "aux"},
		{"ss", "-tan"},
		{"psql", "-c", "SELECT * FROM pg_stat_activity"},
		{"psql", "-c", "SELECT pg_terminate_backend(42)"},
		{"curl", "http://localhost:8000/health"},
	}
	for _, argv := range cmds {
		if err := m.Exec(context.Background(), "exp", "db", nil, io.Discard, io.Discard, argv...); err != nil {
			t.Fatalf("Exec %v: %v", argv, err)
		}
	}

	// Track which ephemeral trial VMs received the real fix command.
	fixed := map[string]bool{}
	var fmu sync.Mutex
	fc.onExec = func(vmID string, argv []string, _ string, _ io.Writer) error {
		if strings.Contains(strings.Join(argv, " "), "pg_terminate_backend") {
			fmu.Lock()
			fixed[vmID] = true
			fmu.Unlock()
		}
		return nil
	}

	// 4. ExtractFix captures "base" Points ONCE, runs ddmin in parallel, and reduces 5 steps -> 1 verified step!
	baseCopy, err := m.Show("base")
	if err != nil {
		t.Fatalf("Show base: %v", err)
	}
	ext, err := m.ExtractFix(context.Background(), ExtractOptions{
		Copy:     "exp",
		Baseline: "base",
		Jobs:     2,
		Check: func(_ context.Context, copyName string, _ time.Time) (bool, string, error) {
			cp, err := m.Show(copyName)
			if err != nil {
				return false, "", err
			}
			fmu.Lock()
			defer fmu.Unlock()
			for _, cm := range cp.Machines {
				if cm.Role == "db" && fixed[cm.Instance] {
					return true, "ok", nil
				}
			}
			return false, "still stuck", nil
		},
	})
	if err != nil {
		t.Fatalf("ExtractFix: %v", err)
	}
	if !ext.Verified || len(ext.MinimalSteps) != 1 || !strings.Contains(ext.MinimalSteps[0].CommandString(), "pg_terminate_backend") {
		t.Fatalf("ExtractFix got %+v", ext)
	}
	// Verify baseline was paused/captured only ONCE across all ddmin trials and baseline Points were cleaned up.
	fc.mu.Lock()
	for _, bm := range baseCopy.Machines {
		if got := fc.pauseCount[bm.Instance]; got != 1 {
			t.Errorf("baseline VM %s paused %d times during ExtractFix, want 1", bm.Instance, got)
		}
	}
	leftoverPoints := len(fc.points)
	fc.mu.Unlock()
	if leftoverPoints != 0 {
		t.Fatalf("expected all ExtractFix baseline points to be removed, got %d left", leftoverPoints)
	}

	// 5. Dry-run Apply does not touch m_db; live Apply runs the 1 verified command on m_db!
	plan, err := m.Apply(context.Background(), ApplyOptions{Originals: ext.Originals, Steps: ext.MinimalSteps, ApplyNow: false})
	if err != nil || !plan.DryRun || plan.Applied {
		t.Fatalf("Apply dry-run: %+v, %v", plan, err)
	}
	applied, err := m.Apply(context.Background(), ApplyOptions{Originals: ext.Originals, Steps: ext.MinimalSteps, ApplyNow: true})
	if err != nil || !applied.Applied {
		t.Fatalf("Apply live: %+v, %v", applied, err)
	}
	fmu.Lock()
	ok := fixed["m_db"]
	fmu.Unlock()
	if !ok {
		t.Fatal("expected Apply to execute verified fix on original m_db")
	}

	// 6. Destroy copies cleanly; originals stay untouched.
	if _, err := m.Destroy(context.Background(), []string{"base", "work", "exp"}); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if _, ok := fc.machines["m_app"]; !ok {
		t.Fatal("original m_app should never be destroyed")
	}
}

func TestFreezeResumesOnPauseFailure(t *testing.T) {
	fc := newFakeCluster()
	fc.failPauseOn = "m_db"
	m := &Manager{
		StateDir: t.TempDir(),
		Client:   &virtax.Client{Runner: fc, Log: io.Discard},
		Sleep:    func(context.Context, time.Duration) error { return nil },
	}
	if _, err := m.Fork(context.Background(), ForkSelector{Machines: []string{"app", "db"}}, []string{"c1"}); err == nil {
		t.Fatal("expected Fork error on pause failure")
	}
	if len(fc.paused) != 0 {
		t.Fatalf("machines left paused after error: %v", fc.paused)
	}
}

func TestConcurrentExecPreservesAllLedgerEntries(t *testing.T) {
	fc := newFakeCluster()
	m := &Manager{
		StateDir: t.TempDir(),
		Client:   &virtax.Client{Runner: fc, Log: io.Discard},
		Sleep:    func(context.Context, time.Duration) error { return nil },
	}
	if _, err := m.Fork(context.Background(), ForkSelector{Machines: []string{"app", "db"}}, []string{"c1"}); err != nil {
		t.Fatalf("Fork: %v", err)
	}

	const n = 10
	if err := inParallel(n, func(i int) error {
		return m.Exec(context.Background(), "c1", "app", nil, io.Discard, io.Discard, "echo", fmt.Sprintf("cmd-%d", i))
	}); err != nil {
		t.Fatalf("parallel Exec: %v", err)
	}
	cp, err := m.Show("c1")
	if err != nil {
		t.Fatalf("Show: %v", err)
	}
	if len(cp.Ledger) != n {
		t.Fatalf("ledger has %d entries, want %d", len(cp.Ledger), n)
	}
}

func TestCancelDuringKeepConnectionsRollsBackCopy(t *testing.T) {
	fc := newFakeCluster()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Cancel context during the keepConnections probe phase by intercepting the
	// second Machines() call after copies boot.
	origRunner := fc
	var listCalls int
	var mu sync.Mutex
	wrapped := cancelAfterMachines{
		base: origRunner,
		onList: func() {
			mu.Lock()
			listCalls++
			n := listCalls
			mu.Unlock()
			// Call 1 = preflight, Call 2 = post-boot IP resolution before keepConnections.
			if n == 2 {
				cancel()
			}
		},
	}

	m := &Manager{
		StateDir: t.TempDir(),
		Client:   &virtax.Client{Runner: wrapped, Log: io.Discard},
		Sleep:    func(context.Context, time.Duration) error { return nil },
	}
	if _, err := m.Fork(ctx, ForkSelector{Machines: []string{"app", "db"}}, []string{"c1"}); err == nil {
		t.Fatal("expected Fork error when canceled during keepConnections")
	}
	if _, err := m.Show("c1"); err == nil {
		t.Fatal("expected canceled copy c1 to be rolled back, not left Ready")
	}
}

type cancelAfterMachines struct {
	base   *fakeCluster
	onList func()
}

func (c cancelAfterMachines) Run(ctx context.Context, cmd run.Cmd) error {
	if len(cmd.Args) >= 2 && cmd.Args[0] == "machine" && cmd.Args[1] == "list" {
		c.onList()
	}
	return c.base.Run(ctx, cmd)
}

func TestApplyRefusesFailedStepUnlessAllowed(t *testing.T) {
	fc := newFakeCluster()
	m := &Manager{
		StateDir: t.TempDir(),
		Client:   &virtax.Client{Runner: fc, Log: io.Discard},
	}
	origs := []OriginMachine{{Role: "db", Instance: "m_db", Name: "db"}}
	steps := []LedgerEntry{{Seq: 1, Role: "db", Argv: []string{"false"}, ExitCode: 1}}

	if _, err := m.Apply(context.Background(), ApplyOptions{Originals: origs, Steps: steps, ApplyNow: false}); err == nil {
		t.Fatal("expected Apply to refuse failed ledger step by default")
	}
	res, err := m.Apply(context.Background(), ApplyOptions{Originals: origs, Steps: steps, ApplyNow: false, AllowFailed: true})
	if err != nil || !res.DryRun || len(res.Steps) != 1 {
		t.Fatalf("Apply with AllowFailed: %+v, %v", res, err)
	}
}

func TestApplyVerifiesOriginalTargets(t *testing.T) {
	origs := []OriginMachine{{Role: "db", Instance: "m_db", Name: "db"}}
	steps := []LedgerEntry{{Seq: 1, Role: "db", Argv: []string{"echo", "ok"}}}

	cases := []struct {
		name   string
		mutate func(*fakeCluster)
	}{
		{"missing", func(fc *fakeCluster) { delete(fc.machines, "m_db") }},
		{"stopped", func(fc *fakeCluster) {
			vm := fc.machines["m_db"]
			vm.Phase = virtax.PhaseStopped
			fc.machines["m_db"] = vm
		}},
		{"renamed", func(fc *fakeCluster) {
			vm := fc.machines["m_db"]
			vm.Name = "other-db"
			fc.machines["m_db"] = vm
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fc := newFakeCluster()
			tc.mutate(fc)
			m := &Manager{
				StateDir: t.TempDir(),
				Client:   &virtax.Client{Runner: fc, Log: io.Discard},
			}
			if _, err := m.Apply(context.Background(), ApplyOptions{Originals: origs, Steps: steps, ApplyNow: true}); err == nil {
				t.Fatalf("expected Apply to refuse %s original VM", tc.name)
			}
			if len(fc.execHistory) != 0 {
				t.Fatalf("expected zero exec calls on refused target, got %v", fc.execHistory)
			}
		})
	}
}

type stubPreserver struct {
	calls int
	kept  int
}

func (s *stubPreserver) Preserve(_ context.Context, _ virtax.Cluster, _ *Copy, _ []ConnNet) (int, error) {
	s.calls++
	return s.kept, nil
}

func TestCustomConnPreserverHook(t *testing.T) {
	fc := newFakeCluster()
	sp := &stubPreserver{kept: 7}
	m := &Manager{
		StateDir:  t.TempDir(),
		Client:    &virtax.Client{Runner: fc, Log: io.Discard},
		Preserver: sp,
		Sleep:     func(context.Context, time.Duration) error { return nil },
	}
	res, err := m.Fork(context.Background(), ForkSelector{Machines: []string{"app", "db"}}, []string{"c1"})
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}
	if sp.calls != 1 || res.Copies[0].Connections != 7 {
		t.Fatalf("custom Preserver calls=%d connections=%d, want 1 and 7", sp.calls, res.Copies[0].Connections)
	}
}
