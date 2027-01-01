package zebra

import (
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mwindower/open-dci/internal/config"
	"github.com/mwindower/open-dci/internal/metalstack"
	"github.com/mwindower/open-dci/internal/metalstack/fakeapi"
)

var update = flag.Bool("update", false, "rewrite golden files")

func active(keys ...string) map[string]bool {
	m := map[string]bool{}
	for _, k := range keys {
		m[k] = true
	}
	return m
}

func ids() map[string]Identity {
	return map[string]Identity{
		// transport in a DCI network
		"gw-a1": {ASN: 4200000016, RouterID: "10.0.0.16", FabricGroups: []string{"FABRIC"}, Interfaces: map[string]string{"uplink0": "FABRIC", "uplink1": "FABRIC"}, TransportRTs: []string{"59920:104100"},
			FabricRTs:  map[uint32][]string{3981: {"59915:3981"}, 3982: {"59915:3982"}},
			Aggregates: active("vrf3981 10.0.16.0/24", "vrf3981 2001:db8:16::/48", "vrf3982 10.0.17.0/24", "vrf3982 2001:db8:17::/48")},
		// transport in the default VRF
		"gw-b1": {ASN: 4200000026, RouterID: "10.0.1.16", FabricGroups: []string{"FABRIC"}, Interfaces: map[string]string{"uplink0": "FABRIC", "uplink1": "FABRIC"},
			FabricRTs:  map[uint32][]string{4011: {"59925:4011"}, 4012: {"59925:4012"}},
			Aggregates: active("vrf4011 10.0.32.0/24", "vrf4011 2001:db8:32::/48", "vrf4012 10.0.33.0/24", "vrf4012 2001:db8:33::/48")},
	}
}

// labConfig loads a lab gateway's config with the networks the lab's
// dci-controller pushes it through the API: those of the fake
// metal-apiserver, mapped for the gateway's partition (the letter in gw-a1).
func labConfig(t *testing.T, node string) *config.Config {
	t.Helper()
	path := "../../lab/configs/" + node + "/open-dci.yaml"
	if node == "gw-a1" {
		path = "testdata/dci-network.yaml" // no lab gateway uses a DCI network
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	api, err := fakeapi.Load("../../lab/configs/core/metal-apiserver.yaml")
	if err != nil {
		t.Fatal(err)
	}
	mapped, skipped := metalstack.Map(api, metalstack.Options{Label: "open-dci.io/stitch", RouteTargetASN: 65535}, node[3:4])
	var nets []config.Network
	var ages []time.Time
	for _, n := range mapped {
		nets, ages = append(nets, n.Network), append(ages, n.Created)
	}
	config.AssignSIDs(nets, ages, cfg.Networks)
	cfg, more := cfg.WithNetworks(nets)
	if len(skipped)+len(more) > 0 {
		t.Fatalf("%s: skipped %+v %+v", node, skipped, more)
	}
	return cfg
}

func render(t *testing.T, cfg *config.Config, id Identity) []string {
	t.Helper()
	out, err := Render(cfg, id)
	if err != nil {
		t.Fatal(err)
	}
	if s := slices.Clone(out); len(slices.Compact(sorted(s))) != len(out) {
		t.Fatal("duplicate lines")
	}
	return out
}

func sorted(s []string) []string { slices.Sort(s); return s }

func has(lines []string, l string) bool { return slices.Contains(lines, l) }

func grep(lines []string, sub string) (out []string) {
	for _, l := range lines {
		if strings.Contains(l, sub) {
			out = append(out, l)
		}
	}
	return out
}

func TestRenderGolden(t *testing.T) {
	for node, id := range ids() {
		t.Run(node, func(t *testing.T) {
			got := strings.Join(render(t, labConfig(t, node), id), "\n") + "\n"
			golden := filepath.Join("testdata", node+".golden")
			if *update {
				if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatal(err)
			}
			if got != string(want) {
				t.Fatalf("rendered config differs from %s (run go test ./internal/zebra -update):\n%s", golden, got)
			}
		})
	}
}

func TestRenderNeedsIdentity(t *testing.T) {
	if _, err := Render(labConfig(t, "gw-b1"), Identity{}); err == nil {
		t.Fatal("no error without ASN and router-id")
	}
}

// Every rendered line must appear verbatim in the running configuration of a
// real gateway, otherwise the drift detection re-applies it forever.
func TestRenderMatchesRunningConfig(t *testing.T) {
	raw, err := os.ReadFile("testdata/gw-a1.running.formal")
	if err != nil {
		t.Fatal(err)
	}
	if m := Missing(render(t, labConfig(t, "gw-a1"), ids()["gw-a1"]), Parse(string(raw))); len(m) > 0 {
		t.Fatalf("not in the running config:\n%s", strings.Join(m, "\n"))
	}
}

func TestRenderTransport(t *testing.T) {
	b := render(t, labConfig(t, "gw-b1"), ids()["gw-b1"])
	for _, l := range []string{"set router bgp afi-safi ipv6 network fd00:dc1:b::/48", "set router bgp afi-safi ipv6 network fd00:dc1:ff::b1/128"} {
		if !has(b, l) {
			t.Errorf("default VRF: missing %q", l)
		}
	}
	if l := grep(b, TransportList); len(l) > 0 {
		t.Errorf("default VRF: %q", l)
	}
	a := render(t, labConfig(t, "gw-a1"), ids()["gw-a1"])
	for _, l := range []string{"set router bgp vrf vrf104100 afi-safi ipv6 network fd00:dc1:a::/48", "set router bgp vrf vrf104100 afi-safi ipv6 network fd00:dc1:ff::a1/128",
		"set ext-community-set DCI-TRANSPORT members rt:59920:104100"} {
		if !has(a, l) {
			t.Errorf("DCI network: missing %q", l)
		}
	}
	if l := grep(a, "set router bgp afi-safi ipv6 network"); len(l) > 0 {
		t.Errorf("DCI network: the locator is announced in the default VRF: %q", l)
	}
}

// A withheld gateway announces neither locator nor loopback; a drained one
// also no type-5 routes, but keeps its VPN routes and networks.
func TestRenderWithholdDrain(t *testing.T) {
	for _, node := range []string{"gw-a1", "gw-b1"} {
		id, cfg := ids()[node], labConfig(t, node)
		normal := render(t, cfg, id)
		id.Withhold = true
		withheld := render(t, cfg, id)
		gone := Missing(normal, withheld)
		want := map[string]int{"gw-a1": 2, "gw-b1": 4}[node] // with "wait-for evpn" in the default VRF
		if len(gone) != want || len(grep(gone, "afi-safi ipv6 network fd00:dc1:")) != want || len(Missing(withheld, normal)) != 0 {
			t.Errorf("%s withheld: gone %q, new %q", node, gone, Missing(withheld, normal))
		}
		id.Withhold, id.Drain = false, true
		drained := render(t, cfg, id)
		if n := Missing(drained, normal); len(n) != 2 || len(grep(n, "set policy DCI-FABRIC-OUT entry 20 ")) != 2 {
			t.Errorf("%s drained: new %q", node, n)
		}
		if len(grep(drained, "fd00:dc1:")) >= len(grep(normal, "fd00:dc1:")) || len(grep(drained, "DCI-EXPORT-")) != len(grep(normal, "DCI-EXPORT-")) {
			t.Errorf("%s drained: locator still announced or VPN routes changed", node)
		}
	}
}

// Only aggregates with hosts are announced, but all are allowed in.
func TestRenderAggregates(t *testing.T) {
	b := render(t, labConfig(t, "gw-b1"), ids()["gw-b1"])
	if !has(b, "set router bgp vrf vrf4011 afi-safi ipv4 network 10.0.32.0/24") || !has(b, "set router static vrf vrf4011 ipv4 route 10.0.32.0/24 nexthop blackhole") {
		t.Error("active aggregate not announced")
	}
	if len(grep(b, "network 10.0.16.0/24")) > 0 || len(grep(b, "route 10.0.16.0/24")) > 0 {
		t.Error("aggregate without hosts announced")
	}
	if !has(b, "set prefix-set DCI-vrf4011 prefixes 10.0.16.0/24 eq 24") {
		t.Error("remote aggregate not in the allowlist")
	}
}

func TestRenderPrefixRules(t *testing.T) {
	cfg := labConfig(t, "gw-b1")
	cfg.Networks[0].Prefixes = []string{"10.9.0.0/16 ge 24 le 28", "10.8.0.0/16 le 32", "10.7.0.0/16"}
	out := render(t, cfg, ids()["gw-b1"])
	for _, l := range []string{"10.9.0.0/16 ge 24", "10.9.0.0/16 le 28", "10.8.0.0/16 le 32", "10.7.0.0/16 eq 16"} {
		if !has(out, "set prefix-set DCI-vrf4011 prefixes "+l) {
			t.Errorf("missing %q", l)
		}
	}
	if len(grep(out, "10.9.0.0/16 eq")) > 0 {
		t.Error("eq next to ge/le")
	}
}

func TestRenderDefaultRoute(t *testing.T) {
	for dir, policy := range map[string]string{config.DefaultImport: ImportPolicy("vrf4011"), config.DefaultExport: ExportPolicy("vrf4011"), "": ""} {
		cfg := labConfig(t, "gw-b1")
		for i := range cfg.Networks {
			cfg.Networks[i].DefaultRoute = ""
		}
		cfg.Networks[0].DefaultRoute = dir
		out := render(t, cfg, ids()["gw-b1"])
		m := grep(out, "match prefix-set "+DefaultSet)
		if dir == "" {
			if len(grep(out, DefaultSet)) > 0 {
				t.Error("default route without defaultRoute")
			}
			continue
		}
		if len(m) != 1 || !strings.HasPrefix(m[0], "set policy "+policy+" ") {
			t.Errorf("%s: %q", dir, m)
		}
		if got := len(grep(out, "local-preference set 50")); (got == 1) != (dir == config.DefaultImport) {
			t.Errorf("%s: %d local-preference lines", dir, got)
		}
	}
}

// The VPN address families run on the base config's sessions; a direct session
// to a remote gateway gets a neighbor and policies of its own.
func TestRenderPeers(t *testing.T) {
	cfg, id := labConfig(t, "gw-b1"), ids()["gw-b1"]
	out := render(t, cfg, id)
	const vpn = "set router bgp neighbor-group FABRIC afi-safi vpnv4 enabled true"
	if !has(out, vpn) || len(grep(out, "router bgp neighbor ")) > 0 || len(grep(out, VPNInPolicy)) > 0 {
		t.Error("sessions to the exits")
	}
	cfg.Peers = []config.Peer{{Address: "fd00:dc1:ff::a1", ASN: 4200000016}}
	out = render(t, cfg, id)
	if has(out, vpn) || !has(out, "set router bgp neighbor fd00:dc1:ff::a1 update-source fd00:dc1:ff::b1") ||
		!has(out, "set router bgp neighbor fd00:dc1:ff::a1 afi-safi vpnv4 policy in "+VPNInPolicy) {
		t.Error("direct session")
	}
}

// Adding a network changes none of the other networks' lines.
func TestRenderStable(t *testing.T) {
	cfg, id := labConfig(t, "gw-b1"), ids()["gw-b1"]
	all := render(t, cfg, id)
	cfg.Networks = cfg.Networks[:1]
	one := render(t, cfg, id)
	if m := Missing(one, all); len(m) > 0 {
		t.Fatalf("the second network changes %q", m)
	}
}

func TestDiscoverBase(t *testing.T) {
	raw, err := os.ReadFile("testdata/running.formal")
	if err != nil {
		t.Fatal(err)
	}
	b, err := DiscoverBase(Parse(string(raw)), "vrf4011")
	if err != nil {
		t.Fatal(err)
	}
	if b.ASN != 4200000026 || b.RouterID != "10.0.1.16" || !b.AdvertiseAllVNI || !b.VRFInstances["vrf4011"] || b.L3VNIs[4011] != "vrf4011" ||
		!slices.Equal(b.FabricGroups, []string{"FABRIC"}) || b.Interfaces["uplink0"] != "FABRIC" || !slices.Equal(b.TransportRTs, []string{"59925:4011"}) || !slices.Equal(b.ImportRTs["vrf4011"], []string{"59925:4011"}) {
		t.Fatalf("base: %+v", b)
	}
	if _, err := DiscoverBase([]string{"set router bgp bfd enabled true"}, ""); err == nil {
		t.Fatal("no error without a BGP instance")
	}
}

// withContainers adds the lines zebra-rs prints for containers.
func withContainers(leaves []string, containers ...string) []string {
	return append(slices.Clone(leaves), containers...)
}

func TestRemovals(t *testing.T) {
	prev := []string{
		"set policy P entry 1000 match prefix-set A", "set policy P entry 1000 action permit",
		"set policy P entry 2000 match prefix-set B", "set policy P entry 2000 action permit",
		"set vrf vrf2 ipv4 route-target import 1:2",
		"set router bgp vrf vrf2 afi-safi evpn router-mac 02:00:00:00:00:01",
		"set router bgp neighbor-group FABRIC policy in OLD",
		"set gone already",
	}
	running := withContainers(prev[:7],
		"set policy P", "set policy P entry 1000", "set policy P entry 2000", "set vrf vrf2", "set router bgp vrf vrf2",
		"set router bgp neighbor-group FABRIC", "set router bgp neighbor-group FABRIC afi-safi evpn enabled true", "set router bgp global as 1")
	for _, c := range []struct {
		name    string
		desired []string
		running []string
		want    []string
	}{
		{"nothing stale", prev, running, nil},
		{"one network goes: its entry and VRFs, not the policy or the base's group", append(slices.Clone(prev[:2]), prev[6]), running,
			[]string{"delete policy P entry 2000", "delete router bgp vrf vrf2", "delete vrf vrf2"}},
		{"a changed value", append(slices.Clone(prev[:5]), "set router bgp vrf vrf2 afi-safi evpn router-mac 02:00:00:00:00:02", prev[6]), running,
			[]string{"delete router bgp vrf vrf2 afi-safi evpn router-mac 02:00:00:00:00:01"}},
		{"a foreign line below keeps the container", append(slices.Clone(prev[:4]), prev[6]), append(slices.Clone(running), "set vrf vrf2 description x"),
			[]string{"delete router bgp vrf vrf2", "delete vrf vrf2 ipv4 route-target import 1:2"}},
		{"everything: only the leaf of the base's group", nil, running,
			[]string{"delete policy P", "delete router bgp neighbor-group FABRIC policy in OLD", "delete router bgp vrf vrf2", "delete vrf vrf2"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := sorted(Removals(prev, c.running, c.desired)); !slices.Equal(got, c.want) {
				t.Fatalf("got  %q\nwant %q", got, c.want)
			}
		})
	}
}

func TestPruned(t *testing.T) {
	afi := "set router bgp vrf vrf1 afi-safi ipv4"
	// the last network goes, the wanted container above it stays
	prev := []string{afi, afi + " network 10.0.0.0/24"}
	if got := Removals(prev, prev, prev[:1]); !slices.Equal(got, []string{"delete router bgp vrf vrf1 afi-safi ipv4 network 10.0.0.0/24"}) {
		t.Fatalf("removals: %q", got)
	}
	desired := []string{"set router bgp vrf vrf1 rd 1:1", afi, "set router bgp vrf vrf1 afi-safi ipv6"}
	if got := Pruned([]string{"delete router bgp vrf vrf1 afi-safi ipv4 network 10.0.0.0/24"}, desired); !slices.Equal(got, []string{afi}) {
		t.Fatalf("%q", got)
	}
}

// vtyctl exits 0 for a rejected commit, and takes anything but set and delete
// lines for a complete configuration.
func TestApply(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "vtyctl")
	script := "#!/bin/sh\nif grep -q bad /dev/stdin; then echo 'error reply: set bad'; else echo applied; fi\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	v := Vtyctl{Path: bin}
	if err := v.Apply([]string{"delete a", "set b"}); err != nil {
		t.Fatal(err)
	}
	if err := v.Apply([]string{"set bad"}); err == nil || !strings.Contains(err.Error(), "error reply") {
		t.Fatalf("rejected commit: %v", err)
	}
	if err := v.Apply([]string{"router:"}); err == nil {
		t.Fatal("accepted a line that would replace the configuration")
	}
}
