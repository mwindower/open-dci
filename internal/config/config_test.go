package config

import (
	"slices"
	"strings"
	"testing"
	"time"
)

const valid = `
gateway:
  locator: fd00:dc1:a::/48
  locatorBlock: fd00:dc1::/32
transport:
  vrf: vrf104100
peers:
  - {address: "fd00:dc1:b::1", asn: 4200000022}
networks:
  - {vrf: vrf3981, vni: 3981, routeTarget: "65535:1001", prefixes: ["10.0.16.0/24 le 32"]}
`

func TestDefaultsAndDerived(t *testing.T) {
	c, err := Parse([]byte(valid))
	if err != nil {
		t.Fatal(err)
	}
	if c.Transport.MTU != DefaultMTU || c.Transport.TenantMTU != DefaultTenantMTU || c.Gateway.NodeLength != 16 {
		t.Fatalf("defaults not applied: %+v", c)
	}
	if c.Transport.Veth != "dci0" || c.Transport.VethPeer != "dci1" {
		t.Fatalf("veth defaults: %+v", c.Transport)
	}
	if got := c.Gateway.Loopback().String(); got != "fd00:dc1:a::1" {
		t.Fatalf("loopback: %s", got)
	}
	if got := c.RDFor(c.Networks[0], "10.0.0.12"); got != "10.0.0.12:3981" {
		t.Fatalf("rd: %s", got)
	}
	if got, err := c.SiteOfOriginFor(4200000016); err != nil || got != "4200000016:10" {
		t.Fatalf("soo: %s, %v", got, err)
	}
	c.Gateway.SiteOfOrigin = "65000:7"
	if got, _ := c.SiteOfOriginFor(4200000016); got != "65000:7" {
		t.Fatalf("explicit soo: %s", got)
	}
}

func TestParseCommunity(t *testing.T) {
	for _, c := range []struct {
		in      string
		wantErr string
	}{
		{"65535:4294967295", ""},
		{"65536:65535", ""},
		{"65536:65536", "16 bits"},
		{"4200000016:1001", ""},
		{"10.0.0.1:65535", ""},
		{"10.0.0.1:65536", "16 bits"},
		{"65535:4294967296", "local part must be a number"},
		{"foo:5", "admin part"},
		{"65535", "want <asn>:<nn>"},
	} {
		_, err := ParseCommunity(c.in)
		if c.wantErr == "" && err != nil || c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)) {
			t.Errorf("%s: got %v, want %q", c.in, err, c.wantErr)
		}
	}
}

func TestValidate(t *testing.T) {
	for _, c := range []struct {
		name, from, to, wantErr string
	}{
		{"locator outside block", "locator: fd00:dc1:a::/48", "locator: fd00:dc2:a::/48", "not inside gateway.locatorBlock"},
		{"node length mismatch", "locator: fd00:dc1:a::/48", "locator: fd00:dc1:a::/56", "nodeLength"},
		{"locator host bits", "locator: fd00:dc1:a::/48", "locator: fd00:dc1:a::1/48", "host bits"},
		{"peer in own locator", `"fd00:dc1:b::1"`, `"fd00:dc1:a::5"`, "inside the own locator"},
		{"peer over IPv4", `"fd00:dc1:b::1"`, `10.0.0.14`, "must be an IPv6 address"},
		{"vpn source over IPv4", "locatorBlock: fd00:dc1::/32\n", "locatorBlock: fd00:dc1::/32\n  vpnSource: 10.0.0.16\n", "gateway.vpnSource"},
		{"peer outside the block", `"fd00:dc1:b::1"`, `"2001:db8:e::a1"`, "set gateway.vpnSource"},
		{"peer with zone", `"fd00:dc1:b::1"`, `"fe80::1%uplink0"`, "peers[0].address"},
		{"peer is the gateway", "locatorBlock: fd00:dc1::/32\n", "locatorBlock: fd00:dc1::/32\n  loopback: fd00:dc1:b::1\n", "own address"},
		{"peer without asn", "asn: 4200000022", "asn: 0", "peers[0].asn"},
		{"bad route target", `"65535:1001"`, `"65535"`, "routeTarget"},
		{"route target local part too wide", `"65535:1001"`, `"4200000016:65536"`, "networks[0].routeTarget"},
		{"rd local part too wide", `routeTarget: "65535:1001"`, `routeTarget: "65535:1001", rd: "10.0.0.1:70000"`, "networks[0].rd"},
		{"soo local part too wide", "locatorBlock: fd00:dc1::/32\n", "locatorBlock: fd00:dc1::/32\n  siteOfOrigin: \"10.0.0.1:70000\"\n", "gateway.siteOfOrigin"},
		{"default soo too wide", "locator: fd00:dc1:a::/48", "locator: fd00:dc1:ffff:ff00::/56\n  nodeLength: 24\n  asn: 4200000016", "set gateway.siteOfOrigin"},
		{"tenant vrf is dci vrf", "vrf: vrf3981", "vrf: vrf104100", "used twice"},
		{"mtu too small", "vrf: vrf104100\n", "vrf: vrf104100\n  mtu: 9000\n", "transport.mtu"},
		{"mtu one byte too small", "vrf: vrf104100\n", "vrf: vrf104100\n  mtu: 9063\n", "transport.mtu"},
		{"unknown field", "vrf: vrf104100\n", "vrf: vrf104100\n  typo: 1\n", "unknown field"},
		{"vni missing", "vni: 3981, ", "", "networks[0].vni: required"},
		{"vni too large", "vni: 3981", "vni: 16777216", "networks[0].vni"},
		{"reserved table", "vni: 3981", "vni: 254", "reserved"},
		{"prefixes missing", `, prefixes: ["10.0.16.0/24 le 32"]`, "", "at least one of aggregates and prefixes"},
		{"aggregate with le", `prefixes: ["10.0.16.0/24 le 32"]`, `aggregates: ["10.0.16.0/24 le 32"]`, "want a plain prefix"},
		{"aggregate with host bits", `prefixes: ["10.0.16.0/24 le 32"]`, `aggregates: [10.0.16.1/24]`, "host bits"},
		{"aggregate default route", `prefixes: ["10.0.16.0/24 le 32"]`, `aggregates: ["::/0"]`, "default route"},
		{"aggregate host route", `prefixes: ["10.0.16.0/24 le 32"]`, `aggregates: [10.0.16.1/32]`, "host route"},
		{"aggregates overlap", `prefixes: ["10.0.16.0/24 le 32"]`, `aggregates: [10.0.16.0/24, 10.0.16.128/25]`, "overlaps 10.0.16.0/24"},
		{"bad defaultRoute", `routeTarget: "65535:1001"`, `routeTarget: "65535:1001", defaultRoute: both`, `want "export" or "import"`},
		{"defaultRoute and default prefix", `routeTarget: "65535:1001", prefixes: ["10.0.16.0/24 le 32"]`, `routeTarget: "65535:1001", defaultRoute: import, prefixes: ["0.0.0.0/0"]`, "matches the default route"},
		{"aggregate also a prefix", `prefixes: ["10.0.16.0/24 le 32"]`, `aggregates: [10.0.16.0/24], prefixes: [10.0.16.0/24]`, "listed twice"},
		{"prefix with host bits", "10.0.16.0/24 le 32", "10.0.16.1/24", "host bits"},
		{"prefix le too small", "10.0.16.0/24 le 32", "10.0.16.0/24 le 24", "between 25 and 32"},
		{"prefix le too large", "10.0.16.0/24 le 32", "10.0.16.0/24 le 33", "between 25 and 32"},
		{"prefix ge above le", "10.0.16.0/24 le 32", "10.0.16.0/24 ge 30 le 28", "ge must not be larger"},
		{"prefix garbage", "10.0.16.0/24 le 32", "10.0.16.0/24 lt 32", "want PREFIX"},
		{"prefix listed twice", `"10.0.16.0/24 le 32"]`, `"10.0.16.0/24 le 32", "10.0.16.0/24  le 32"]`, "listed twice"},
		{"peer by interface", `{address: "fd00:dc1:b::1", asn: 4200000022}`, `{interface: uplink0}`, "unknown field"},
		{"sid in zebra-rs's range", "vni: 3981", "vni: 3981, sid: 57344", "networks[0].sid"},
		{"vni without a possible default sid", "vni: 3981", "vni: 57344", "networks[0].sid: required"},
		{"vrf named like a provisioned device", "vrf: vrf3981", "vrf: dcibr5", "name of a device open-dci creates"},
		{"vrf named like the veth", "vrf: vrf3981", "vrf: dci1", "name of a device open-dci creates"},
		{"vxlan source not ipv4", "locatorBlock: fd00:dc1::/32\n", "locatorBlock: fd00:dc1::/32\n  vxlanSources: [\"fd00::/8\"]\n", "gateway.vxlanSources[0]"},
		{"vxlan source host bits", "locatorBlock: fd00:dc1::/32\n", "locatorBlock: fd00:dc1::/32\n  vxlanSources: [10.0.0.1/24]\n", "gateway.vxlanSources[0]"},
		{"bad vtep", "locatorBlock: fd00:dc1::/32\n", "locatorBlock: fd00:dc1::/32\n  vtep: fd00::1\n", "gateway.vtep"},
	} {
		t.Run(c.name, func(t *testing.T) {
			raw := strings.Replace(valid, c.from, c.to, 1)
			if raw == valid {
				t.Fatalf("test case does not modify the config")
			}
			_, err := Parse([]byte(raw))
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("want error containing %q, got %v", c.wantErr, err)
			}
		})
	}
}

// The smallest transport MTU that carries a full-size tenant packet: IPv6
// header (40 B) and SRH with one segment (24 B) on top.
func TestSmallestTransportMTU(t *testing.T) {
	raw := strings.Replace(valid, "vrf: vrf104100\n", "vrf: vrf104100\n  mtu: 9064\n", 1)
	c, err := Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if c.Transport.MTU != 9064 {
		t.Fatalf("mtu %d, want 9064", c.Transport.MTU)
	}
}

func TestDefaultVRFTransport(t *testing.T) {
	c, err := Parse([]byte(strings.Replace(valid, "transport:\n  vrf: vrf104100\n", "", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if c.Transport.InVRF() {
		t.Fatal("transport without vrf must run in the default VRF")
	}
}

func TestLabConfigsValid(t *testing.T) {
	for _, fw := range []string{"gw-a1", "gw-a2", "gw-b1", "gw-b2", "gw-c1", "gw-c2"} {
		if _, err := Load("../../lab/configs/" + fw + "/open-dci.yaml"); err != nil {
			t.Errorf("%s: %v", fw, err)
		}
	}
}

func TestProvisioned(t *testing.T) {
	c, err := Parse([]byte(valid + `  - {vrf: vrf3983, vni: 3983, table: 2000, routeTarget: "65535:1003", prefixes: ["10.0.18.0/24"]}
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Networks[0].Table != 3981 || c.Networks[1].Table != 2000 {
		t.Fatalf("table defaults to the vni: %+v", c.Networks)
	}
	if c.Networks[0].BridgeName() != "dcibr3981" || c.Networks[0].VxlanName() != "dcivx3981" {
		t.Fatalf("device names: %s %s", c.Networks[0].BridgeName(), c.Networks[0].VxlanName())
	}
	for _, dup := range []string{"vni: 3981, table: 7", "vni: 3984, table: 3981"} {
		raw := valid + "  - {vrf: vrf3984, " + dup + ", routeTarget: \"65535:1004\", prefixes: [10.0.19.0/24]}\n"
		if _, err := Parse([]byte(raw)); err == nil || !strings.Contains(err.Error(), "used twice") {
			t.Errorf("%s: want duplicate error, got %v", dup, err)
		}
	}
}

func TestPrefixRules(t *testing.T) {
	n := Network{Prefixes: []string{"10.0.16.0/24 le 32", "0.0.0.0/0", "2001:db8::/32 ge 48 le 64"}}
	v4, v6 := n.PrefixRules()
	if len(v4) != 2 || len(v6) != 1 {
		t.Fatalf("v4 %v v6 %v", v4, v6)
	}
	for got, want := range map[string]string{
		v4[0].String(): "10.0.16.0/24 le 32",
		v4[1].String(): "0.0.0.0/0", // a bare prefix matches exactly: only the default route
		v6[0].String(): "2001:db8::/32 ge 48 le 64",
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestAggregates(t *testing.T) {
	c, err := Parse([]byte(strings.Replace(valid, `prefixes: ["10.0.16.0/24 le 32"]`,
		`aggregates: [10.0.16.0/24, "2001:db8:16::/48"], prefixes: ["0.0.0.0/0"]`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	n := c.Networks[0]
	a4, a6 := n.AggregatePrefixes()
	if len(a4) != 1 || a4[0].String() != "10.0.16.0/24" || len(a6) != 1 || a6[0].String() != "2001:db8:16::/48" {
		t.Fatalf("aggregates: v4 %v v6 %v", a4, a6)
	}
	// aggregates are matched exactly in the allowlist, before the prefixes
	v4, v6 := n.PrefixRules()
	if len(v4) != 2 || v4[0].String() != "10.0.16.0/24" || v4[1].String() != "0.0.0.0/0" {
		t.Fatalf("v4 rules: %v", v4)
	}
	if len(v6) != 1 || v6[0].String() != "2001:db8:16::/48" {
		t.Fatalf("v6 rules: %v", v6)
	}
}

func TestMaxPrefixesDefault(t *testing.T) {
	_, err := Parse([]byte(valid))
	if err != nil {
		t.Fatal(err)
	}
}

func TestPeerAddresses(t *testing.T) {
	c, err := Parse([]byte(strings.Replace(valid, `  - {address: "fd00:dc1:b::1", asn: 4200000022}`, "  - {address: \"fd00:dc1:c::1\", asn: 4200000014}\n  - {address: \"fd00:dc1:b::1\", asn: 4200000022}", 1)))
	if err != nil || len(c.Peers) != 2 {
		t.Fatalf("two peers: %v", err)
	}
	dup := strings.Replace(valid, `  - {address: "fd00:dc1:b::1", asn: 4200000022}`, "  - {address: \"fd00:dc1:c::1\", asn: 1}\n  - {address: \"fd00:dc1:c::1\", asn: 1}", 1)
	if _, err := Parse([]byte(dup)); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("want duplicate address error, got %v", err)
	}
}

// Without networks, a config is valid: they can come from the API.
func TestNoNetworks(t *testing.T) {
	raw := strings.Replace(valid, "networks:\n  - {vrf: vrf3981, vni: 3981, routeTarget: \"65535:1001\", prefixes: [\"10.0.16.0/24 le 32\"]}\n", "", 1)
	if raw == valid {
		t.Fatal("test case does not modify the config")
	}
	if c, err := Parse([]byte(raw)); err != nil || len(c.Networks) != 0 {
		t.Fatalf("no networks: %v", err)
	}
}

// SIDs: the VNI if it fits; otherwise hashed, oldest network first, so a
// new network never moves an existing SID.
func TestAssignSIDs(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2026, 1, d, 0, 0, 0, 0, time.UTC) }
	static := []Network{{VRF: "vrf3981", VNI: 3981}, {VRF: "big", VNI: 100000, SID: 7}}
	nets := []Network{
		{VRF: "vrf100000", VNI: 100000}, // day 1: hashed
		{VRF: "vrf131072", VNI: 131072}, // day 2: hashed
		{VRF: "vrf4011", VNI: 4011},     // day 3: the VNI
		{VRF: "vrf3981b", VNI: 3981},    // day 4: VNI taken by a static network: hashed
		{VRF: "pinned", VNI: 5000, SID: 42},
	}
	ages := []time.Time{day(1), day(2), day(3), day(4), day(5)}
	AssignSIDs(nets, ages, static)
	seen := map[uint32]bool{3981: true, 7: true}
	for _, n := range nets {
		if n.SID == 0 || n.SID > MaxSIDFunction || seen[n.SID] {
			t.Fatalf("%s: SID %d (%v)", n.VRF, n.SID, nets)
		}
		seen[n.SID] = true
	}
	if nets[2].SID != 4011 || nets[4].SID != 42 {
		t.Fatalf("VNI or pinned SID not kept: %v", nets)
	}
	// a newer network whose VNI is an existing hashed SID gets another one,
	// and nothing moves
	before := []uint32{nets[0].SID, nets[1].SID, nets[2].SID, nets[3].SID}
	more := append(slices.Clone(nets), Network{VRF: "new", VNI: before[0]})
	for i := range more {
		if more[i].VRF != "pinned" {
			more[i].SID = 0
		}
	}
	AssignSIDs(more, append(ages, day(9)), static)
	for i, sid := range before {
		if more[i].SID != sid {
			t.Fatalf("%s moved from %d to %d", more[i].VRF, sid, more[i].SID)
		}
	}
	if more[5].SID == before[0] {
		t.Fatal("new network took an existing SID")
	}
}

func TestWithNetworks(t *testing.T) {
	c, err := Parse([]byte(valid))
	if err != nil {
		t.Fatal(err)
	}
	src := []Network{
		{Group: "ok", VRF: "vrf4000", VNI: 4000, SID: 4000, RouteTarget: "65535:20000000", Aggregates: []string{"10.1.0.0/24"}},
		{Group: "vni", VRF: "vrf9", VNI: 3981, SID: 9, RouteTarget: "65535:20000001", Aggregates: []string{"10.2.0.0/24"}},
		{Group: "rt", VRF: "vrf4001", VNI: 4001, SID: 4001, RouteTarget: "65535:1001", Aggregates: []string{"10.3.0.0/24"}},
		{Group: "rt2", VRF: "vrf4002", VNI: 4002, SID: 4002, RouteTarget: "65535:20000000", Aggregates: []string{"10.4.0.0/24"}},
		{Group: "bad", VRF: "vrf4003", VNI: 4003, SID: 4003, RouteTarget: "65535:20000003", Aggregates: []string{"10.5.0.0/32"}},
	}
	merged, skipped := c.WithNetworks(src)
	if len(merged.Networks) != 2 || merged.Networks[1].Group != "ok" || len(c.Networks) != 1 {
		t.Fatalf("merged: %+v (static %+v)", merged.Networks, c.Networks)
	}
	var groups []string
	for _, s := range skipped {
		groups = append(groups, s.Group)
	}
	if strings.Join(groups, " ") != "vni rt rt2 bad" {
		t.Fatalf("skipped: %+v", skipped)
	}
	if err := merged.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestSIDAddr(t *testing.T) {
	c := Config{Gateway: Gateway{Locator: "fd00:dc1:a::/48"}}
	if got := c.SIDAddr(Network{SID: 3981}).String(); got != "fd00:dc1:a:f8d::" {
		t.Fatalf("/48: %s", got)
	}
	c.Gateway.Locator = "fd00:dc1:a:b000::/52"
	if got := c.SIDAddr(Network{SID: 0xf8d}).String(); got != "fd00:dc1:a:b0f8:d000::" {
		t.Fatalf("/52: %s", got)
	}
}
