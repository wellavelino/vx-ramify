package fork

import (
	"fmt"
	"net/netip"
	"strings"
	"testing"
)

func mustAddr(s string) netip.Addr { return netip.MustParseAddr(s) }
func mustAP(s string) netip.AddrPort {
	return netip.MustParseAddrPort(s)
}

func TestParseConnProbeAndOpenState(t *testing.T) {
	// 10.64.0.2 = 0200400A in little-endian hex; 10.64.0.3 = 0300400A; port 5432 = 1538, 40000 = 9C40
	sample := `tools
reserved 39000,39005-39010
rp_all 1
rp_eth0 1
  sl  local_address rem_address   st
   0: 0200400A:9C40 0300400A:1538 01 00000000:00000000
   1: 0200400A:1538 00000000:0000 0A 00000000:00000000
   2: 0000000000000000FFFF00000300400A:1538 0000000000000000FFFF00000200400A:9C40 01 00:00
`
	got := parseConnProbe(sample)
	if !got.tools || got.reserved != "39000,39005-39010" || got.rpAll != "1" || got.rpEth0 != "1" {
		t.Fatalf("probe header mismatch: %+v", got)
	}
	if len(got.conns) != 2 {
		t.Fatalf("got %d conns, want 2: %+v", len(got.conns), got.conns)
	}
	if got.conns[0].self != mustAP("10.64.0.2:40000") || got.conns[0].peer != mustAP("10.64.0.3:5432") {
		t.Fatalf("conn[0] = %+v", got.conns[0])
	}
	if got.conns[1].self != mustAP("10.64.0.3:5432") || got.conns[1].peer != mustAP("10.64.0.2:40000") {
		t.Fatalf("conn[1] = %+v", got.conns[1])
	}
}

func TestPlanConnsMultiGenerationBranching(t *testing.T) {
	// Simulate branching copy c1 -> c2:
	// - Original IPs were 10.64.0.2 (app) and 10.64.0.3 (db)
	// - c1 had wire IPs 10.64.1.2 (app) and 10.64.1.3 (db)
	// - c2 gets wire IPs 10.64.2.2 (app) and 10.64.2.3 (db)
	// One socket originated in prod (10.64.0.2:40001 <-> 10.64.0.3:5432),
	// and a second socket was opened inside c1 (10.64.1.2:40002 <-> 10.64.1.3:5432).
	nets := []connNet{
		{olds: []netip.Addr{mustAddr("10.64.1.2"), mustAddr("10.64.0.2")}, now: mustAddr("10.64.2.2")},
		{olds: []netip.Addr{mustAddr("10.64.1.3"), mustAddr("10.64.0.3")}, now: mustAddr("10.64.2.3")},
	}
	ends := []connEnd{
		{
			tools: true, rpAll: "1", rpEth0: "1",
			conns: []conn{
				{self: mustAP("10.64.0.2:40001"), peer: mustAP("10.64.0.3:5432")},
				{self: mustAP("10.64.1.2:40002"), peer: mustAP("10.64.1.3:5432")},
			},
		},
		{
			tools: true, rpAll: "0", rpEth0: "0",
			conns: []conn{
				{self: mustAP("10.64.0.3:5432"), peer: mustAP("10.64.0.2:40001")},
				{self: mustAP("10.64.1.3:5432"), peer: mustAP("10.64.1.2:40002")},
			},
		},
	}

	plans, kept, reason := planConns(nets, ends)
	if reason != "" || kept != 2 {
		t.Fatalf("planConns: kept=%d reason=%q", kept, reason)
	}
	in0 := plans[0].incoming()
	if !strings.Contains(in0, "nft delete table ip "+nftTable) {
		t.Fatalf("incoming should flush prior nft table for branching:\n%s", in0)
	}
	if !strings.Contains(in0, "ip addr replace 10.64.0.2/32 dev lo") || !strings.Contains(in0, "ip addr replace 10.64.1.2/32 dev lo") {
		t.Fatalf("incoming missing both generation lo aliases:\n%s", in0)
	}
	if !strings.Contains(in0, "echo 2 >"+rpFilterEth0) {
		t.Fatalf("incoming should relax strict rp_filter=1:\n%s", in0)
	}
	out0 := plans[0].outgoing()
	if !strings.Contains(out0, "ip saddr set 10.64.2.2 ip daddr set 10.64.2.3") {
		t.Fatalf("outgoing missing rewrite to new generation IPs:\n%s", out0)
	}
}

func TestPlanConnsRefusesIPCollision(t *testing.T) {
	// Machine 0's old IP (10.64.0.2) collides with Machine 1's new IP (10.64.0.2)!
	nets := []connNet{
		{olds: []netip.Addr{mustAddr("10.64.0.2")}, now: mustAddr("10.64.0.3")},
		{olds: []netip.Addr{mustAddr("10.64.0.3")}, now: mustAddr("10.64.0.2")},
	}
	ends := []connEnd{
		{tools: true, conns: []conn{{self: mustAP("10.64.0.2:40000"), peer: mustAP("10.64.0.3:5432")}}},
		{tools: true, conns: []conn{{self: mustAP("10.64.0.3:5432"), peer: mustAP("10.64.0.2:40000")}}},
	}
	_, _, reason := planConns(nets, ends)
	if !strings.Contains(reason, "collides") {
		t.Fatalf("expected IP collision refusal, got reason=%q", reason)
	}
}

func TestPlanConnsRefusesOversizedReservedPorts(t *testing.T) {
	nets := []connNet{
		{olds: []netip.Addr{mustAddr("10.64.0.2")}, now: mustAddr("10.64.1.2")},
		{olds: []netip.Addr{mustAddr("10.64.0.3")}, now: mustAddr("10.64.1.3")},
	}
	var c0, c1 []conn
	for i := range 200 {
		p := uint16(30000 + i)
		c0 = append(c0, conn{self: netip.AddrPortFrom(mustAddr("10.64.0.2"), p), peer: mustAP("10.64.0.3:5432")})
		c1 = append(c1, conn{self: mustAP("10.64.0.3:5432"), peer: netip.AddrPortFrom(mustAddr("10.64.0.2"), p)})
	}
	hugeReserved := strings.Repeat("10000,", 600) + "10001"
	ends := []connEnd{
		{tools: true, reserved: hugeReserved, conns: c0},
		{tools: true, conns: c1},
	}
	_, _, reason := planConns(nets, ends)
	if !strings.Contains(reason, fmt.Sprintf("exceeds %d bytes", maxReservedBytes)) {
		t.Fatalf("expected reserved byte limit refusal, got reason=%q", reason)
	}
}

func TestBranchedCopyFlushesStaleRulesAndLoopback(t *testing.T) {
	// Machine 0 kept only its gen1 socket (10.64.1.2), so gen0 alias 10.64.0.2 is stale.
	// Machine 2 has no kept sockets at all, so its inherited nft table + lo aliases must be flushed.
	nets := []connNet{
		{olds: []netip.Addr{mustAddr("10.64.1.2"), mustAddr("10.64.0.2")}, now: mustAddr("10.64.2.2")},
		{olds: []netip.Addr{mustAddr("10.64.1.3"), mustAddr("10.64.0.3")}, now: mustAddr("10.64.2.3")},
		{olds: []netip.Addr{mustAddr("10.64.1.4"), mustAddr("10.64.0.4")}, now: mustAddr("10.64.2.4")},
	}
	ends := []connEnd{
		{tools: true, conns: []conn{{self: mustAP("10.64.1.2:40001"), peer: mustAP("10.64.1.3:5432")}}},
		{tools: true, conns: []conn{{self: mustAP("10.64.1.3:5432"), peer: mustAP("10.64.1.2:40001")}}},
		{tools: true},
	}
	plans, kept, reason := planConns(nets, ends)
	if reason != "" || kept != 1 {
		t.Fatalf("planConns: kept=%d reason=%q", kept, reason)
	}
	for i := range plans {
		plans[i].branched = true
	}
	in0 := plans[0].incoming()
	if !strings.Contains(in0, "ip addr del 10.64.0.2/32 dev lo") {
		t.Fatalf("machine 0 should remove stale gen0 alias:\n%s", in0)
	}
	in2 := plans[2].incoming()
	if !strings.Contains(in2, "nft delete table ip "+nftTable) || !strings.Contains(in2, "ip addr del 10.64.0.4/32 dev lo") {
		t.Fatalf("machine 2 (no kept conns) should flush inherited nft table and lo aliases:\n%s", in2)
	}
	flush0 := flushInheritedScript(nets[0])
	if !strings.Contains(flush0, "nft delete table ip "+nftTable) || !strings.Contains(flush0, "ip addr del 10.64.0.2/32 dev lo") {
		t.Fatalf("flushInheritedScript missing cleanup:\n%s", flush0)
	}
}
