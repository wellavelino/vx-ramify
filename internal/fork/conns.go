package fork

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/wellavelino/vx-ramify/internal/virtax"
)

// Stateless TCP connection preservation across IP reassignment.
//
// When Virtax boots a forked/branched VM onto a new isolated network, eth0 gets
// a new IPv4 and Virtax's eBPF anti-spoofing drops packets sourced from the old
// IP. keepConnections preserves open inter-VM TCP sockets without modifying the
// guest applications:
//
//  1. Pulls authoritative old -> now IPs from Virtax (never trusting guests).
//  2. Probes /proc/net/tcp{,6} in every VM and computes the strict mutual
//     intersection of open sockets across peers (including multi-generation
//     historical aliases when branching a copy).
//  3. Phase 1 (incoming, all VMs): aliases old IPs onto lo, reserves local
//     ephemeral ports in ip_local_reserved_ports, relaxes strict rp_filter, and
//     installs prerouting (-350, notrack) rules rewriting (peer.now, self.now)
//     to (peer.sock, self.sock).
//  4. Phase 2 (outgoing, all VMs — strictly after Phase 1 completes everywhere):
//     installs output (-350, notrack) + postrouting (300) rules rewriting
//     (self.sock, peer.sock) to (self.now, peer.now).
//
// Because Phase 1 finishes everywhere before Phase 2 starts anywhere, no peer
// emits a TCP RST for an untranslated packet. On partial failure, undo() strips
// all rules and restores sysctls cleanly.

const (
	// maxKept caps total kept sockets per copy.
	maxKept = 500
	// maxReservedBytes keeps the single write to ip_local_reserved_ports safely
	// below Linux's 4096-byte PAGE_SIZE write chunk boundary.
	maxReservedBytes = 3800
	keepTimeout      = 20 * time.Second
	maxProbe         = 8 << 20

	nftTable      = "vx_ramify_kept"
	reservedPorts = "/proc/sys/net/ipv4/ip_local_reserved_ports"
	rpFilterAll   = "/proc/sys/net/ipv4/conf/all/rp_filter"
	rpFilterEth0  = "/proc/sys/net/ipv4/conf/" + virtax.NetDevice + "/rp_filter"
	guestPath     = "export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin\n"
)

const connProbe = guestPath + `command -v ip >/dev/null && command -v nft >/dev/null && echo tools
echo "reserved $(cat ` + reservedPorts + ` 2>/dev/null || true)"
echo "rp_all $(cat ` + rpFilterAll + ` 2>/dev/null || echo 0)"
echo "rp_eth0 $(cat ` + rpFilterEth0 + ` 2>/dev/null || echo 0)"
cat /proc/net/tcp /proc/net/tcp6 2>/dev/null
true
`

type conn struct{ self, peer netip.AddrPort }

// peerAddrPair maps a socket's (selfSockIP, peerSockIP) to wire IPs (selfNow, peerNow).
type addrPair struct {
	selfSock netip.Addr
	peerSock netip.Addr
	peerNow  netip.Addr
}

// connNet describes one VM's known socket IPv4s (current + historical aliases
// across branch generations) and its newly assigned IPv4 in this copy.
type connNet struct {
	olds []netip.Addr // authoritative IPs sockets inside the source VM may hold
	now  netip.Addr   // authoritative new eth0 IPv4 in the copy
}

// connNets resolves authoritative old/new IPv4s from Virtax's machine list.
func connNets(list []virtax.Machine, srcAddrs [][]netip.Addr, c *Copy) ([]connNet, error) {
	at := map[string]netip.Addr{}
	for _, v := range list {
		at[v.ID] = v.Address()
	}
	nets := make([]connNet, len(c.Machines))
	for i, cm := range c.Machines {
		now := at[cm.Instance]
		if !now.Is4() {
			return nil, fmt.Errorf("virtax reports no IPv4 address for copy machine %s (%s)", cm.Role, cm.Instance)
		}
		var olds []netip.Addr
		for _, a := range srcAddrs[i] {
			if a.Is4() && !slices.Contains(olds, a) {
				olds = append(olds, a)
			}
		}
		if len(olds) == 0 {
			return nil, fmt.Errorf("virtax reports no source IPv4 address for machine %s", cm.Role)
		}
		nets[i] = connNet{olds: olds, now: now}
	}
	return nets, nil
}

type connEnd struct {
	tools    bool
	reserved string
	rpAll    string
	rpEth0   string
	conns    []conn
}

func parseConnProbe(out string) connEnd {
	var e connEnd
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		switch {
		case len(f) == 1 && f[0] == "tools":
			e.tools = true
		case len(f) == 2 && f[0] == "reserved" && strings.Trim(f[1], "0123456789,-") == "":
			e.reserved = f[1]
		case len(f) == 2 && f[0] == "rp_all" && (f[1] == "0" || f[1] == "1" || f[1] == "2"):
			e.rpAll = f[1]
		case len(f) == 2 && f[0] == "rp_eth0" && (f[1] == "0" || f[1] == "1" || f[1] == "2"):
			e.rpEth0 = f[1]
		case len(f) > 3 && strings.HasSuffix(f[0], ":"):
			self, ok1 := parseProcAddr(f[1])
			peer, ok2 := parseProcAddr(f[2])
			if ok1 && ok2 && openState(f[3]) {
				e.conns = append(e.conns, conn{self, peer})
			}
		}
	}
	return e
}

// openState reports whether a /proc/net/tcp state can still carry data:
// ESTABLISHED (01), FIN_WAIT1 (04), FIN_WAIT2 (05), CLOSE_WAIT (08),
// LAST_ACK (09), CLOSING (0B).
func openState(s string) bool {
	return slices.Contains([]string{"01", "04", "05", "08", "09", "0B"}, s)
}

func parseProcAddr(s string) (netip.AddrPort, bool) {
	host, port, _ := strings.Cut(s, ":")
	b, err := hex.DecodeString(host)
	p, perr := strconv.ParseUint(port, 16, 16)
	if err != nil || perr != nil || len(b)%4 != 0 {
		return netip.AddrPort{}, false
	}
	for i := 0; i < len(b); i += 4 {
		binary.BigEndian.PutUint32(b[i:], binary.LittleEndian.Uint32(b[i:]))
	}
	a, ok := netip.AddrFromSlice(b)
	a = a.Unmap()
	return netip.AddrPortFrom(a, uint16(p)), ok && a.Is4()
}

type connPlan struct {
	now      netip.Addr
	kept     bool
	branched bool
	reserved string
	rpAll    string
	rpEth0   string
	loAddrs  map[netip.Addr]bool
	staleLo  []netip.Addr // inherited lo aliases from parent generation no longer needed
	ports    map[uint16]bool
	groups   map[addrPair][]conn
}

// planConns computes the mutual intersection of open inter-VM sockets and
// validates safety invariants (tools present, no IP collision, port bitmap size).
func planConns(nets []connNet, ends []connEnd) (plans []connPlan, kept int, reason string) {
	// Map every known old IP to its owning machine index, ensuring no ambiguity.
	owner := map[netip.Addr]int{}
	for i, n := range nets {
		for _, old := range n.olds {
			if prev, dup := owner[old]; dup && prev != i {
				return nil, 0, fmt.Sprintf("duplicate source address %s across machines", old)
			}
			owner[old] = i
		}
	}

	// Build per-machine set of valid sockets whose local IP belongs to machine i.
	has := make([]map[conn]bool, len(ends))
	for i, e := range ends {
		has[i] = map[conn]bool{}
		for _, c := range e.conns {
			if ownerIdx, ok := owner[c.self.Addr()]; ok && ownerIdx == i {
				has[i][c] = true
			}
		}
	}

	// Map new wire IPs to detect cross-machine collision if an old IP were placed on lo.
	newOwner := map[netip.Addr]int{}
	for i, n := range nets {
		newOwner[n.now] = i
	}

	plans = make([]connPlan, len(ends))
	for i := range ends {
		p := connPlan{
			now:      nets[i].now,
			reserved: ends[i].reserved,
			rpAll:    ends[i].rpAll,
			rpEth0:   ends[i].rpEth0,
			loAddrs:  map[netip.Addr]bool{},
			ports:    map[uint16]bool{},
			groups:   map[addrPair][]conn{},
		}
		for c := range has[i] {
			k, ok := owner[c.peer.Addr()]
			if !ok || !has[k][conn{c.peer, c.self}] {
				continue
			}
			kept++
			p.kept = true
			if c.self.Addr() != p.now {
				if peerIdx, clash := newOwner[c.self.Addr()]; clash && peerIdx != i {
					reason = fmt.Sprintf("cannot alias %s on lo: collides with another copy machine's new address", c.self.Addr())
				}
				p.loAddrs[c.self.Addr()] = true
			}
			if k != i {
				p.ports[c.self.Port()] = true
				pair := addrPair{selfSock: c.self.Addr(), peerSock: c.peer.Addr(), peerNow: nets[k].now}
				p.groups[pair] = append(p.groups[pair], c)
			}
		}
		for _, old := range nets[i].olds {
			if old != p.now && !p.loAddrs[old] {
				p.staleLo = append(p.staleLo, old)
			}
		}
		slices.SortFunc(p.staleLo, func(a, b netip.Addr) int { return a.Compare(b) })
		if p.kept && !ends[i].tools {
			reason = "a machine lacks ip or nft: install iproute2 and nftables before forking"
		}
		if len(p.ports) > 0 && len(p.reservedString()) > maxReservedBytes {
			reason = fmt.Sprintf("reserved port list exceeds %d bytes", maxReservedBytes)
		}
		plans[i] = p
	}
	kept /= 2
	if kept > maxKept {
		reason = fmt.Sprintf("found %d open connections; vx-ramify keeps at most %d", kept, maxKept)
	}
	return plans, kept, reason
}

func (p connPlan) reservedString() string {
	var ports []string
	for _, port := range slices.Sorted(maps.Keys(p.ports)) {
		ports = append(ports, strconv.Itoa(int(port)))
	}
	if p.reserved != "" {
		ports = append(ports, p.reserved)
	}
	return strings.Join(ports, ",")
}

func reserveCmd(ports string) string {
	return "echo '" + ports + "' | cat >" + reservedPorts + "\n"
}

func (p connPlan) sortedAddrs() []netip.Addr {
	return slices.SortedFunc(maps.Keys(p.loAddrs), func(a, b netip.Addr) int { return a.Compare(b) })
}

func (p connPlan) sortedGroups() []addrPair {
	return slices.SortedFunc(maps.Keys(p.groups), func(a, b addrPair) int {
		if d := a.selfSock.Compare(b.selfSock); d != 0 {
			return d
		}
		if d := a.peerSock.Compare(b.peerSock); d != 0 {
			return d
		}
		return a.peerNow.Compare(b.peerNow)
	})
}

// flushInheritedScript removes any inherited parent nftables table and old lo
// aliases inside a branched child copy when no connections are kept on that VM.
func flushInheritedScript(n connNet) string {
	var b strings.Builder
	b.WriteString(guestPath)
	b.WriteString("nft delete table ip " + nftTable + " 2>/dev/null || true\n")
	for _, old := range n.olds {
		if old != n.now {
			fmt.Fprintf(&b, "ip addr del %s/32 dev lo 2>/dev/null || true\n", old)
		}
	}
	b.WriteString("true\n")
	return b.String()
}

// incoming installs Phase 1 rules: lo aliases, port reservations, loose rp_filter,
// and prerouting rewrite of incoming wire packets to socket addresses.
// Deletes any prior nftTable and stale lo aliases so branching a copy works cleanly.
func (p connPlan) incoming() string {
	if !p.kept {
		if !p.branched {
			return ""
		}
		var b strings.Builder
		b.WriteString(guestPath)
		b.WriteString("nft delete table ip " + nftTable + " 2>/dev/null || true\n")
		for _, a := range p.staleLo {
			fmt.Fprintf(&b, "ip addr del %s/32 dev lo 2>/dev/null || true\n", a)
		}
		b.WriteString("true\n")
		return b.String()
	}
	var b strings.Builder
	b.WriteString(guestPath + "set -e\n")
	b.WriteString("nft delete table ip " + nftTable + " 2>/dev/null || true\n")
	for _, a := range p.staleLo {
		fmt.Fprintf(&b, "ip addr del %s/32 dev lo 2>/dev/null || true\n", a)
	}
	for _, a := range p.sortedAddrs() {
		fmt.Fprintf(&b, "ip addr replace %s/32 dev lo\n", a)
	}
	if len(p.groups) == 0 {
		return b.String()
	}
	b.WriteString(reserveCmd(p.reservedString()))
	// Strict rp_filter=1 drops incoming translated packets whose rewritten saddr
	// does not match eth0's direct subnet; switch to loose mode (2) if strict.
	if p.rpAll == "1" {
		b.WriteString("echo 2 >" + rpFilterAll + " 2>/dev/null || true\n")
	}
	if p.rpEth0 == "1" {
		b.WriteString("echo 2 >" + rpFilterEth0 + " 2>/dev/null || true\n")
	}
	b.WriteString("nft -f - <<'RULES'\ntable ip " + nftTable + " {\n\tchain incoming {\n\t\ttype filter hook prerouting priority -350;\n")
	for _, g := range p.sortedGroups() {
		fmt.Fprintf(&b, "\t\tip saddr %s ip daddr %s tcp sport . tcp dport { %s } ip saddr set %s ip daddr set %s notrack\n",
			g.peerNow, p.now, portPairs(p.groups[g], true), g.peerSock, g.selfSock)
	}
	b.WriteString("\t}\n}\nRULES\n")
	return b.String()
}

// outgoing installs Phase 2 rules after incoming has completed on all VMs.
func (p connPlan) outgoing() string {
	if len(p.groups) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(guestPath + "set -e\nnft -f - <<'RULES'\ntable ip " + nftTable + " {\n\tchain local {\n\t\ttype filter hook output priority -350;\n")
	for _, g := range p.sortedGroups() {
		fmt.Fprintf(&b, "\t\tip saddr %s ip daddr %s tcp sport . tcp dport { %s } notrack\n",
			g.selfSock, g.peerSock, portPairs(p.groups[g], false))
	}
	b.WriteString("\t}\n\tchain outgoing {\n\t\ttype filter hook postrouting priority 300;\n")
	for _, g := range p.sortedGroups() {
		fmt.Fprintf(&b, "\t\tip saddr %s ip daddr %s tcp sport . tcp dport { %s } ip saddr set %s ip daddr set %s\n",
			g.selfSock, g.peerSock, portPairs(p.groups[g], false), p.now, g.peerNow)
	}
	b.WriteString("\t}\n}\nRULES\n")
	return b.String()
}

// undo rolls back incoming/outgoing changes atomically on partial failure.
func (p connPlan) undo() string {
	if !p.kept {
		return ""
	}
	var b strings.Builder
	b.WriteString(guestPath)
	b.WriteString("nft delete table ip " + nftTable + " 2>/dev/null || true\n")
	for _, a := range p.sortedAddrs() {
		fmt.Fprintf(&b, "ip addr del %s/32 dev lo 2>/dev/null || true\n", a)
	}
	if len(p.groups) > 0 {
		b.WriteString(reserveCmd(p.reserved))
		if p.rpAll == "1" {
			b.WriteString("echo 1 >" + rpFilterAll + " 2>/dev/null || true\n")
		}
		if p.rpEth0 == "1" {
			b.WriteString("echo 1 >" + rpFilterEth0 + " 2>/dev/null || true\n")
		}
	}
	b.WriteString("! nft list table ip " + nftTable + " >/dev/null 2>&1\n")
	return b.String()
}

func portPairs(conns []conn, in bool) string {
	var out []string
	for _, c := range conns {
		from, to := c.self.Port(), c.peer.Port()
		if in {
			from, to = to, from
		}
		out = append(out, fmt.Sprintf("%d . %d", from, to))
	}
	slices.Sort(out)
	return strings.Join(out, ", ")
}

type limitedBuffer struct {
	buf  bytes.Buffer
	left int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.left -= len(p); b.left < 0 {
		return 0, errors.New("guest probe output exceeded limit")
	}
	return b.buf.Write(p)
}

func (m *Manager) keepConnections(ctx context.Context, c *virtax.Client, cp *Copy, nets []connNet) (int, error) {
	work, cancel := context.WithTimeout(ctx, keepTimeout)
	defer cancel()
	n := len(cp.Machines)
	each := func(ctx context.Context, script func(i int) string, use func(i int, out string)) error {
		return inParallel(n, func(i int) error {
			s := script(i)
			if s == "" {
				return nil
			}
			out := limitedBuffer{left: maxProbe}
			err := c.Exec(ctx, cp.Machines[i].Instance, strings.NewReader(s), &out, "timeout", "-k", "1", "5", "bash", "-s")
			if err == nil && use != nil {
				use(i, out.buf.String())
			}
			return err
		})
	}
	ends := make([]connEnd, n)
	if err := each(work, func(int) string { return connProbe }, func(i int, out string) { ends[i] = parseConnProbe(out) }); err != nil {
		return 0, err
	}
	plans, kept, reason := planConns(nets, ends)
	branched := cp.Parent != ""
	for i := range plans {
		plans[i].branched = branched
	}
	if reason != "" {
		if branched {
			_ = each(work, func(i int) string { return flushInheritedScript(nets[i]) }, nil)
		}
		return 0, errors.New(reason)
	}
	if kept == 0 {
		if branched {
			if err := each(work, func(i int) string { return flushInheritedScript(nets[i]) }, nil); err != nil {
				return 0, err
			}
		}
		return 0, nil
	}
	err := each(work, func(i int) string { return plans[i].incoming() }, nil)
	if err == nil {
		err = each(work, func(i int) string { return plans[i].outgoing() }, nil)
	}
	if err == nil {
		return kept, nil
	}
	if ctx.Err() != nil {
		return 0, err
	}
	clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), keepTimeout)
	defer cancel()
	if uerr := each(clean, func(i int) string { return plans[i].undo() }, nil); uerr != nil {
		err = fmt.Errorf("%w; rollback of nftables rules also failed: %w", err, uerr)
	}
	return 0, err
}
