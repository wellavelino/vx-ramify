package fork

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/wellavelino/vx-ramify/internal/run"
	"github.com/wellavelino/vx-ramify/internal/virtax"
)

type netnsRunner struct {
	fail string
}

func (r netnsRunner) Run(ctx context.Context, c run.Cmd) error {
	b, err := io.ReadAll(c.Stdin)
	if err != nil {
		return err
	}
	if c.Args[2] == r.fail && bytes.Contains(b, []byte("chain outgoing")) {
		return errors.New("injected outgoing failure")
	}
	c.Stdin = bytes.NewReader(b)
	args := append([]string{"netns", "exec", "vr-" + c.Args[2]}, c.Args[6:]...)
	cmd := exec.CommandContext(ctx, "ip", args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = c.Stdin, c.Stdout, os.Stderr
	return cmd.Run()
}

func inNetns(t *testing.T, id string, f func() error) {
	t.Helper()
	done := make(chan error)
	go func() {
		runtime.LockOSThread()
		fd, err := unix.Open("/run/netns/vr-"+id, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err == nil {
			err = errors.Join(unix.Setns(fd, unix.CLONE_NEWNET), unix.Close(fd))
		}
		if err == nil {
			err = f()
		}
		done <- err
	}()
	if err := <-done; err != nil {
		t.Fatalf("in %s: %v", id, err)
	}
}

func sh(t *testing.T, script string) {
	t.Helper()
	if out, err := exec.Command("bash", "-ec", script).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", script, err, out)
	}
}

// TestKeepConnectionsForReal verifies live TCP socket survival across two
// generations of IP reassignment (fork + branch) in real Linux network
// namespaces, including strict rp_filter=1 and atomic undo on partial failure.
// Run as root: VX_RAMIFY_TEST_NETNS=1 go test ./internal/fork -run ForReal -v
func TestKeepConnectionsForReal(t *testing.T) {
	if os.Getenv("VX_RAMIFY_TEST_NETNS") == "" {
		t.Skip("VX_RAMIFY_TEST_NETNS is not set")
	}
	ids := []string{"app", "db", "cache"}
	t.Cleanup(func() {
		for _, id := range append(ids, "net") {
			_ = exec.Command("ip", "netns", "del", "vr-"+id).Run()
		}
	})
	sh(t, "ip netns add vr-net; ip -n vr-net link add br0 type bridge; ip -n vr-net link set br0 up")
	for i, id := range ids {
		sh(t, fmt.Sprintf(`ip netns add vr-%[1]s
ip link add eth0 netns vr-%[1]s type veth peer name %[1]s netns vr-net
ip -n vr-net link set %[1]s master br0 up
ip -n vr-%[1]s link set lo up; ip -n vr-%[1]s link set eth0 up
ip -n vr-%[1]s addr add 10.64.0.%[2]d/24 dev eth0
ip netns exec vr-%[1]s sysctl -qw net.ipv4.conf.all.rp_filter=1 net.ipv4.conf.eth0.rp_filter=1`, id, i+2))
	}
	sh(t, "ip netns exec vr-app bash -c 'echo 40000 40099 >/proc/sys/net/ipv4/ip_local_port_range; echo 39000 >/proc/sys/net/ipv4/ip_local_reserved_ports'")

	echo := func(id string) {
		inNetns(t, id, func() error {
			l, err := net.Listen("tcp", ":5432")
			if err != nil {
				return err
			}
			t.Cleanup(func() { _ = l.Close() })
			go func() {
				for {
					c, err := l.Accept()
					if err != nil {
						return
					}
					go func() { _, _ = io.Copy(c, c); _ = c.Close() }()
				}
			}()
			return nil
		})
	}
	echo("db")
	echo("cache")

	dial := func(id, addr string) (c net.Conn) {
		inNetns(t, id, func() (err error) {
			c, err = net.DialTimeout("tcp", addr+":5432", 3*time.Second)
			return err
		})
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	talk := func(c net.Conn, s string) error {
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		if _, err := fmt.Fprintln(c, s); err != nil {
			return err
		}
		got, err := bufio.NewReader(c).ReadString('\n')
		if err == nil && got != s+"\n" {
			err = fmt.Errorf("got %q, want %q", got, s+"\n")
		}
		return err
	}

	var open []net.Conn
	for range 20 {
		open = append(open, dial("app", "10.64.0.3"))
	}
	open = append(open, dial("app", "10.64.0.4"), dial("db", "10.64.0.4"))
	for _, c := range open {
		if err := talk(c, "before"); err != nil {
			t.Fatal(err)
		}
	}

	cp := &Copy{}
	var nets1 []connNet
	for i, id := range ids {
		cp.Machines = append(cp.Machines, CopyMachine{Role: id, Instance: id})
		nets1 = append(nets1, connNet{
			olds: []netip.Addr{netip.AddrFrom4([4]byte{10, 64, 0, byte(i + 2)})},
			now:  netip.AddrFrom4([4]byte{10, 64, 1, byte(i + 2)}),
		})
	}

	// Simulate Virtax moving the forked VMs onto 10.64.1.0/24 with router on br0.
	sh(t, "ip -n vr-net addr add 10.64.1.1/24 dev br0; ip netns exec vr-net sysctl -qw net.ipv4.ip_forward=1")
	for i, id := range ids {
		sh(t, fmt.Sprintf("ip -n vr-%[1]s addr replace 10.64.1.%[2]d/24 dev eth0; ip -n vr-%[1]s addr del 10.64.0.%[2]d/24 dev eth0; ip -n vr-%[1]s route replace default via 10.64.1.1", id, i+2))
	}

	m := &Manager{}
	// First verify atomic undo on partial outgoing failure.
	if _, err := m.keepConnections(context.Background(), &virtax.Client{Runner: netnsRunner{fail: "db"}}, cp, nets1); err == nil {
		t.Fatal("expected injected outgoing failure")
	}

	// Now succeed on Generation 1 (10.64.0.x -> 10.64.1.x).
	kept, err := m.keepConnections(context.Background(), &virtax.Client{Runner: netnsRunner{}}, cp, nets1)
	if err != nil {
		t.Fatalf("gen1 keepConnections: %v", err)
	}
	if kept != len(open) {
		t.Fatalf("gen1 kept=%d, want %d", kept, len(open))
	}
	for _, c := range open {
		if err := talk(c, "gen1"); err != nil {
			t.Fatalf("gen1 talk: %v", err)
		}
	}

	// Open a new connection on Generation 1 IPs, then simulate branching to Generation 2 (10.64.2.0/24).
	gen1Conn := dial("app", "10.64.1.3")
	if err := talk(gen1Conn, "gen1-new"); err != nil {
		t.Fatalf("gen1 new conn: %v", err)
	}
	open = append(open, gen1Conn)

	sh(t, "ip -n vr-net addr add 10.64.2.1/24 dev br0")
	var nets2 []connNet
	for i, id := range ids {
		sh(t, fmt.Sprintf("ip -n vr-%[1]s addr replace 10.64.2.%[2]d/24 dev eth0; ip -n vr-%[1]s addr del 10.64.1.%[2]d/24 dev eth0; ip -n vr-%[1]s route replace default via 10.64.2.1", id, i+2))
		nets2 = append(nets2, connNet{
			olds: []netip.Addr{
				netip.AddrFrom4([4]byte{10, 64, 1, byte(i + 2)}),
				netip.AddrFrom4([4]byte{10, 64, 0, byte(i + 2)}),
			},
			now: netip.AddrFrom4([4]byte{10, 64, 2, byte(i + 2)}),
		})
	}
	kept2, err := m.keepConnections(context.Background(), &virtax.Client{Runner: netnsRunner{}}, cp, nets2)
	if err != nil {
		t.Fatalf("gen2 keepConnections: %v", err)
	}
	if kept2 != len(open) {
		t.Fatalf("gen2 kept=%d, want %d", kept2, len(open))
	}
	for _, c := range open {
		if err := talk(c, "gen2"); err != nil {
			t.Fatalf("gen2 talk: %v", err)
		}
	}
	// Verify big transfer on surviving multi-generation socket.
	big := strings.Repeat("x", 1<<20)
	if err := talk(open[0], big); err != nil {
		t.Fatalf("1MiB transfer on gen2 socket: %v", err)
	}
}
