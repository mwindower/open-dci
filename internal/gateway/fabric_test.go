package gateway

import (
	"maps"
	"reflect"
	"slices"
	"testing"

	"github.com/mwindower/open-dci/internal/config"
)

func TestParseFabric(t *testing.T) {
	var tbl []evpnRoute
	load(t, "testdata/gw-b1.evpn.json", &tbl)
	nets := []config.Network{testNetwork()}
	f := parseFabric(nets, tbl)
	// only partition B has hosts; the own aggregates don't count
	for _, a := range nets[0].Aggregates {
		want := a == "10.0.32.0/24" || a == "2001:db8:32::/48"
		if f.Aggregates["vrf4011 "+a] != want {
			t.Errorf("%s: active %v, want %v", a, !want, want)
		}
	}
	// not the other tenant's VNI, which isn't configured
	if !maps.EqualFunc(f.RTs, map[uint32][]string{4011: {"59925:4011"}}, slices.Equal[[]string]) {
		t.Errorf("route targets: %v", f.RTs)
	}
	host := func(prefix, rt string, weight int) evpnRoute {
		return evpnRoute{Type: 5, Prefix: prefix, ExtComm: "RT:" + rt + " ET:8", Weight: weight}
	}
	for _, c := range []struct {
		name  string
		route evpnRoute
		want  bool
	}{
		{"host", host("[5]:[0]:[32]:[10.0.32.10]", "1:4011", 0), true},
		{"more specific range", host("[5]:[0]:[25]:[10.0.32.128]", "1:4011", 0), true},
		{"the aggregate itself", host("[5]:[0]:[24]:[10.0.32.0]", "1:4011", 0), false},
		{"own route", host("[5]:[0]:[32]:[10.0.32.10]", "1:4011", ownWeight), false},
		{"other VNI", host("[5]:[0]:[32]:[10.0.32.10]", "1:4012", 0), false},
		{"other range", host("[5]:[0]:[32]:[10.0.33.10]", "1:4011", 0), false},
	} {
		if got := parseFabric(nets, []evpnRoute{c.route}).Aggregates["vrf4011 10.0.32.0/24"]; got != c.want {
			t.Errorf("%s: active %v", c.name, got)
		}
	}
	if !f.equal(parseFabric(nets, tbl)) || f.equal(parseFabric(nets, nil)) {
		t.Error("equal")
	}
}

func TestStickyRTs(t *testing.T) {
	got := stickyRTs([]config.Network{{VRF: "vrf1", VNI: 1}, {VRF: "vrf2", VNI: 2}},
		map[uint32][]string{1: {"20:1"}}, map[string][]string{"vrf1": {"10:1", "20:1", "10:9"}, "base": {"5:5"}})
	if want := (map[uint32][]string{1: {"10:1", "20:1"}, 2: {}}); !reflect.DeepEqual(got[1], want[1]) || len(got[2]) != 0 || len(got) != 2 {
		t.Fatalf("got %v", got)
	}
}
