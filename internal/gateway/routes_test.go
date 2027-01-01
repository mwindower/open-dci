package gateway

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"github.com/mwindower/open-dci/internal/config"
)

// The testdata is zebra-rs's output on the lab's gw-b1 (vrf4011, VNI 4011),
// before the policies marked type-5 routes with the own route target.

const testASN = 4200000026

func load(t *testing.T, file string, v any) {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatal(err)
	}
}

func testNetwork() config.Network {
	return config.Network{VRF: "vrf4011", VNI: 4011, Aggregates: []string{"10.0.16.0/24", "10.0.32.0/24", "10.0.48.0/24", "2001:db8:16::/48", "2001:db8:32::/48", "2001:db8:48::/48"}}
}

func TestEVPNRoutes(t *testing.T) {
	var tbl []evpnRoute
	load(t, "testdata/gw-b1.evpn.json", &tbl)
	got := evpnRoutes(tbl, 4011)
	sortRoutes(&Routes{EVPN: got})
	type key struct {
		adv                 bool
		rd, prefix, nexthop string
	}
	var keys []key
	for _, e := range got {
		keys = append(keys, key{e.Advertised, e.RD, e.Prefix, e.NextHop})
		if !reflect.DeepEqual(e.RTs, []string{"59925:4011"}) || e.Paths != 1 {
			t.Errorf("%s: RTs %v, paths %d", e.Prefix, e.RTs, e.Paths)
		}
	}
	// received: the fabric's host routes; own: the aggregates. Not the other
	// tenant's routes, nor the type-3 route.
	want := []key{
		{false, "10.0.1.11:4", "10.0.32.10/32", "10.0.1.11"},
		{false, "10.0.1.11:4", "2001:db8:32::10/128", "10.0.1.11"},
		{true, "10.0.1.16:4011", "10.0.16.0/24", "10.0.1.16"},
		{true, "10.0.1.16:4011", "10.0.32.0/24", "10.0.1.16"},
		{true, "10.0.1.16:4011", "10.0.48.0/24", "10.0.1.16"},
		{true, "10.0.1.16:4011", "2001:db8:16::/48", "10.0.1.16"},
		{true, "10.0.1.16:4011", "2001:db8:32::/48", "10.0.1.16"},
		{true, "10.0.1.16:4011", "2001:db8:48::/48", "10.0.1.16"},
	}
	if !reflect.DeepEqual(keys, want) {
		t.Errorf("got\n%v\nwant\n%v", keys, want)
	}
}

func TestNetworkRoutes(t *testing.T) {
	var bgp []vrfRoute
	load(t, "testdata/gw-b1.vrf4011-ipv4.json", &bgp)
	installed := map[string][]string{"10.0.16.0/24": {"fd00:dc1:a:f8d::"}, "10.0.32.0/24": nil, "10.0.32.10/32": nil}
	r := networkRoutes(testNetwork(), testASN, bgp, installed, nil)
	wantLocal := []LocalRoute{
		{Prefix: "10.0.32.0/24", Aggregate: true, Exported: true, Installed: true},
		{Prefix: "10.0.32.10/32", NextHop: "10.0.1.16", ASPath: "4200000024 4200000023 4200000021 4200000025", Installed: true},
	}
	wantRemote := []RemoteRoute{
		{Prefix: "10.0.16.0/24", SIDs: []string{"fd00:dc1:a:f8d::"}, ASPath: "4200000024 4200000018 4200000016", Paths: 2, Installed: true},
		{Prefix: "10.0.48.0/24", ASPath: "4200000024 4200000034 4200000036", Paths: 2},
	}
	if !reflect.DeepEqual(r.Local, wantLocal) {
		t.Errorf("local:\n%+v\nwant\n%+v", r.Local, wantLocal)
	}
	if !reflect.DeepEqual(r.Remote, wantRemote) {
		t.Errorf("remote:\n%+v\nwant\n%+v", r.Remote, wantRemote)
	}
	if l, rem := tallyRoutes(bgp, testASN); l != 2 || rem != 2 {
		t.Errorf("tally: %d local, %d remote", l, rem)
	}
}

func TestExported(t *testing.T) {
	n := testNetwork()
	n.Prefixes = []string{"10.9.0.0/16 ge 24 le 28", "10.8.0.0/16 le 32"}
	for p, want := range map[string]bool{"10.0.32.0/24": true, "10.0.32.10/32": false, "10.9.1.0/24": true, "10.9.0.0/16": false, "10.9.1.1/32": false,
		"10.8.0.0/16": true, "10.8.1.1/32": true, "0.0.0.0/0": false, "2001:db8:32::/48": true} {
		if exported(n, p) != want {
			t.Errorf("%s: want %v", p, want)
		}
	}
	n.DefaultRoute = config.DefaultExport
	if !exported(n, "0.0.0.0/0") {
		t.Error("exported default route")
	}
}

func TestASPlain(t *testing.T) {
	for in, want := range map[string]string{"64086.59928 65001 64086.59922": "4200000024 65001 4200000018", "": ""} {
		if got := asPlain(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}

func TestSelectNetworks(t *testing.T) {
	c := &config.Config{Networks: []config.Network{{VRF: "vrf3981", VNI: 3981}, {VRF: "vrf3982", VNI: 3982}}}
	for sel, want := range map[string][]string{"": nil, "all": {"vrf3981", "vrf3982"}, "vrf3982": {"vrf3982"}, "3981": {"vrf3981"}} {
		ns, err := SelectNetworks(c, sel)
		var got []string
		for _, n := range ns {
			got = append(got, n.VRF)
		}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %v %v, want %v", sel, got, err, want)
		}
	}
	if _, err := SelectNetworks(c, "vrf1"); err == nil {
		t.Error("unknown VRF: no error")
	}
}
