package bench

import (
	"net"
	"net/netip"
	"reflect"
	"strings"
	"testing"

	"github.com/mwindower/open-dci/internal/gateway"
)

var genMAC = net.HardwareAddr{2, 0, 0, 0, 0, 0x99}

func testInfo(m Mode) *Info {
	i := &Info{Mode: m, MAC: "02:00:00:00:00:01", RMACs: []string{"02:00:00:00:00:02", "02:00:00:00:00:03"}}
	if m == ModeDCI {
		i.DCIRMAC = "02:00:00:00:00:04"
	}
	return i
}

func TestGatewayConfig(t *testing.T) {
	for _, m := range []Mode{ModeDefault, ModeDCI} {
		cfg, err := gatewayConfig(m, 300, "eth1")
		if err != nil {
			t.Fatalf("%s: %v", m, err)
		}
		if len(cfg.Networks) != 300 || cfg.Transport.InVRF() != (m == ModeDCI) {
			t.Errorf("%s: %d networks, transport %+v", m, len(cfg.Networks), cfg.Transport)
		}
		// the measured ingress filter is the complete one
		if got := len(gateway.FilterRules(cfg)); got != 6 {
			t.Errorf("%s: %d filter rules, want 6", m, got)
		}
	}
	for _, n := range []int{0, MaxTenants + 1} {
		if _, err := gatewayConfig(ModeDefault, n, "eth1"); err == nil {
			t.Errorf("%d tenants accepted", n)
		}
	}
	if got := sid(localLocator, 1).String(); got != "fd00:dc1:a:7d2::" {
		t.Errorf("SID %s", got)
	}
}

func TestFrames(t *testing.T) {
	for _, m := range []Mode{ModeDefault, ModeDCI} {
		for _, d := range []Direction{Encap, Decap} {
			frames, err := Frames(Traffic{Dir: d, Size: 64, Tenants: 2, Flows: 100, FlowLabel: true}, testInfo(m), genMAC)
			if err != nil {
				t.Fatal(err)
			}
			if len(frames) != 200 {
				t.Fatalf("%d frames, want 200", len(frames))
			}
			entropy := map[uint32]bool{}
			for i, f := range frames {
				p, err := Parse(f)
				if err != nil {
					t.Fatalf("%s %s: %v", m, d, err)
				}
				if p.Size != 64 {
					t.Fatalf("tenant packet of %d bytes", p.Size)
				}
				if d == Encap {
					if !reflect.DeepEqual(p.VNIs, []uint32{tenantVNI(i % 2)}) || p.SRv6Dst.IsValid() {
						t.Fatalf("%s encap input: %+v", m, p)
					}
					entropy[uint32(f[34])<<8|uint32(f[35])] = true // outer UDP source port
					continue
				}
				if p.SRv6Dst != sid(localLocator, i%2) || p.SRv6Bytes != 64 || (m == ModeDCI) != (len(p.VNIs) == 1) {
					t.Fatalf("%s decap input: %+v", m, p)
				}
				entropy[p.FlowLabel] = true
			}
			if len(entropy) < 95 {
				t.Errorf("%s %s: only %d different outer headers for 100 flows", m, d, len(entropy))
			}
		}
	}
	frames, err := Frames(Traffic{Dir: Decap, Size: 64, Tenants: 1, Flows: 10}, testInfo(ModeDefault), genMAC)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range frames {
		if p, _ := Parse(f); p.FlowLabel != 0 {
			t.Fatalf("flow label %d although switched off", p.FlowLabel)
		}
	}
	for _, bad := range []Traffic{{Dir: Both, Size: 64, Tenants: 3, Flows: 1}, {Dir: Both, Size: 27, Tenants: 1, Flows: 1}, {Dir: Both, Size: 64, Tenants: 1}} {
		if _, err := Frames(bad, testInfo(ModeDefault), genMAC); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}

func TestForwarded(t *testing.T) {
	parse := func(p []byte, typ uint16) *Parsed {
		t.Helper()
		out, err := Parse(ether(genMAC, genMAC, typ, p))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	f := makeFlow(3, Encap)
	inner := tenantPacket(f, 100)
	in := parse(vxlan(leafVTEP, tenantVNI(1), 5, ether(genMAC, genMAC, etherIPv4, inner)), etherIPv4)
	lo := netip.MustParseAddr(localLoopback)
	good := srv6(lo, sid(remoteLocator, 1), 7, inner)
	if err := Forwarded(in, parse(good, etherIPv6), ModeDefault); err != nil {
		t.Errorf("correct SRv6 packet: %v", err)
	}
	inDCI := vxlan(exitVTEP, dciVNI, 7, ether(genMAC, genMAC, etherIPv6, good))
	if err := Forwarded(in, parse(inDCI, etherIPv4), ModeDCI); err != nil {
		t.Errorf("correct packet in the DCI network: %v", err)
	}
	for name, c := range map[string]struct {
		out  *Parsed
		mode Mode
	}{
		"unchanged":       {in, ModeDefault},
		"wrong tenant":    {parse(srv6(lo, sid(remoteLocator, 0), 7, inner), etherIPv6), ModeDefault},
		"own locator":     {parse(srv6(lo, sid(localLocator, 1), 7, inner), etherIPv6), ModeDefault},
		"wrong source":    {parse(srv6(netip.MustParseAddr("fd00:dc1:ff::a2"), sid(remoteLocator, 1), 7, inner), etherIPv6), ModeDefault},
		"another flow":    {parse(srv6(lo, sid(remoteLocator, 1), 7, tenantPacket(makeFlow(4, Encap), 100)), etherIPv6), ModeDefault},
		"plain":           {parse(inner, etherIPv4), ModeDefault},
		"outside the DCI": {parse(good, etherIPv6), ModeDCI},
	} {
		if err := Forwarded(in, c.out, c.mode); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// the way back
	back := parse(srv6(netip.MustParseAddr(remoteGateway), sid(localLocator, 1), 7, inner), etherIPv6)
	if err := Forwarded(back, in, ModeDefault); err != nil {
		t.Errorf("correct VXLAN packet: %v", err)
	}
}

func TestSearch(t *testing.T) {
	// a DUT that forwards everything up to its capacity
	for _, capacity := range []float64{0, 5e4, 7e5, 4e6} {
		runs := 0
		run := func(pps float64) (*Result, error) {
			runs++
			return &Result{Offered: pps, Forwarded: min(pps, capacity)}, nil
		}
		top, _ := run(3e6)
		r, err := search(top, 0.001, run)
		if err != nil {
			t.Fatal(err)
		}
		want := min(capacity, 3e6)
		if r.Forwarded < want*0.96 || r.Forwarded > want || r.Loss() > 0.001 {
			t.Errorf("capacity %.0f: found %.0f (loss %.3f)", capacity, r.Forwarded, r.Loss())
		}
		if runs > 13 {
			t.Errorf("capacity %.0f: %d measurements", capacity, runs)
		}
	}
}

func TestCPUs(t *testing.T) {
	const statA = "cpu  1 1 1 1 1 1 1 1 0 0\ncpu0 10 0 0 90 0 0 0 0 0 0\ncpu2 0 0 0 100 0 0 0 0 0 0\nintr 5\n"
	const statB = "cpu  1 1 1 1 1 1 1 1 0 0\ncpu0 10 0 0 190 0 0 0 0 0 0\ncpu2 0 0 5 125 0 0 70 0 0 0\nintr 5\n"
	soft := func(a, b string) string {
		tail := " 0 0 0 0 0 0 0 0 0 0 0 "
		return a + tail + "00000000 0 0\n" + b + tail + "00000002 0 0\n"
	}
	a, err := parseCPUs(statA, soft("00000010", "00000000"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := parseCPUs(statB, soft("00000011", "000000ff"))
	if err != nil {
		t.Fatal(err)
	}
	u := usage(&Stats{CPUs: a}, &Stats{CPUs: b}, nil)
	if u.Busy != 0.75 || u.Used != 1 || u.Hottest != 255.0/256 {
		t.Errorf("usage %+v", u)
	}
	if u := usage(&Stats{CPUs: a}, &Stats{CPUs: b}, []int{0}); u.Busy != 0 || u.Hottest != 1 {
		t.Errorf("usage of CPU 0 only: %+v", u)
	}
	if s := share(&Stats{CPUs: a}, &Stats{CPUs: b}, []int{2}); s != 255.0/256 {
		t.Errorf("share of CPU 2: %v", s)
	}
	got, err := ParseCPUs("1,4-6")
	if err != nil || !reflect.DeepEqual(got, []int{1, 4, 5, 6}) {
		t.Errorf("CPU list: %v %v", got, err)
	}
	for _, bad := range []string{"a", "3-1", "-1", "1,,2"} {
		if _, err := ParseCPUs(bad); err == nil {
			t.Errorf("CPU list %q accepted", bad)
		}
	}
	if m := cpuMask([]int{0, 33}); m != "2,00000001" {
		t.Errorf("mask %q", m)
	}
}

func TestReport(t *testing.T) {
	rs := []*Result{{Traffic: Traffic{Dir: Encap, Size: 1400}, Mode: ModeDefault, Kind: "max", Offered: 2e6, Forwarded: 1e6, Usage: Usage{Busy: 2, Used: 2, Hottest: 0.5}}}
	var table, csv strings.Builder
	if err := WriteTable(&table, rs); err != nil {
		t.Fatal(err)
	}
	if s := table.String(); !strings.Contains(s, "0.500") || !strings.Contains(s, "50.0 %") || !strings.Contains(s, "11.20") || strings.Contains(s, "generator") {
		t.Errorf("table:\n%s", s)
	}
	rs[0].Offered = 1e6
	table.Reset()
	WriteTable(&table, rs)
	if !strings.Contains(table.String(), "generator was the limit") {
		t.Errorf("no hint that the generator was the limit:\n%s", table.String())
	}
	if err := WriteCSV(&csv, rs); err != nil || strings.Count(csv.String(), "\n") != 2 {
		t.Errorf("csv (%v):\n%s", err, csv.String())
	}
}

func TestNextHops(t *testing.T) {
	const seg = "fd00:dc1:b:7d1::"
	n := &nextHops{style: RoutesZebra, dev: "eth1", index: 5, paths: 2}
	id, cmds := n.objects(seg)
	want := "nexthop add id 1 encap seg6 mode encap segs " + seg + " via fe80::99 dev eth1 onlink\n" +
		"nexthop add id 2 encap seg6 mode encap segs " + seg + " via fe80::9a dev eth1 onlink\n" +
		"nexthop add id 3 group 1/2\n"
	if id != "3" || cmds != want {
		t.Errorf("group %s:\n%s", id, cmds)
	}
	n.paths = 1
	if id, cmds := n.objects(""); id != "4" || cmds != "nexthop add id 4 via fe80::99 dev eth1 onlink\n" {
		t.Errorf("single %s:\n%s", id, cmds)
	}

	n.style = RoutesFRR
	if r := n.legacy(7, remoteNet, seg); r.Table != 7 || r.Encap == nil || r.Via == nil || r.LinkIndex != 5 || len(r.MultiPath) != 0 {
		t.Errorf("one path: %+v", r)
	}
	n.paths = 2
	if r := n.legacy(0, remoteLocator, ""); len(r.MultiPath) != 2 || r.MultiPath[1].Gw.String() != "fe80::9a" || r.LinkIndex != 0 {
		t.Errorf("two paths: %+v", r)
	}
	if _, err := ParseRouteStyle("bird"); err == nil {
		t.Error("unknown route style accepted")
	}
}
