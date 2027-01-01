//go:build e2e

package lab

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/mwindower/open-dci/lab/internal/bmp"
)

// The gateways' zebra-rs (base config, not open-dci) reports its VPN and EVPN
// routes with BMP to the station on the core (lab/cmd/bmpstation).

// bmpPeers returns what the station has from a gateway.
func bmpPeers(gw string) ([]bmp.Peer, error) {
	out, err := lab.Exec("core", "wget", "-q", "-O-", "http://127.0.0.1:5001/")
	if err != nil {
		return nil, err
	}
	var state map[string][]bmp.Peer
	if err := json.Unmarshal([]byte(out), &state); err != nil {
		return nil, err
	}
	if state[gw] == nil {
		return nil, fmt.Errorf("%s: no BMP session", gw)
	}
	return state[gw], nil
}

// bmpRoute checks in how many of a gateway's RIBs of a kind ("loc-rib": 1,
// "post-policy": one per exit) the prefix is, with any route distinguisher.
func bmpRoute(gw, rib, family, prefix string, want int) func() error {
	return func() error {
		peers, err := bmpPeers(gw)
		if err != nil {
			return err
		}
		n := 0
		for _, p := range peers {
			if p.RIB == rib && slices.ContainsFunc(p.Routes[family], func(r string) bool { return strings.HasSuffix(r, " "+prefix) }) {
				n++
			}
		}
		if n != want {
			return fmt.Errorf("%s: %s %s in %d %s tables at the BMP station, want %d", gw, family, prefix, n, rib, want)
		}
		return nil
	}
}

// Every gateway reports the remote partitions' VPN routes, from both exits
// and as selected, and its own fabric's host routes (EVPN type-5).
func TestBMP(t *testing.T) {
	checks := map[string]func() error{}
	add := func(gw, rib, family, prefix string, want int) {
		checks[strings.Join([]string{gw, rib, family, prefix}, " ")] = bmpRoute(gw, rib, family, prefix, want)
	}
	for _, f := range flows {
		for _, gw := range f[0].gws {
			for family, prefix := range map[string]string{"ipv4-vpn": f[1].net4, "ipv6-vpn": f[1].net6} {
				add(gw, "loc-rib", family, prefix, 1)
				add(gw, "post-policy", family, prefix, 2)
			}
		}
	}
	for _, m := range machines {
		for _, gw := range m.gws {
			add(gw, "loc-rib", "evpn", m.v4+"/32", 1)
			add(gw, "loc-rib", "evpn", m.v6+"/128", 1)
		}
	}
	waitAll(t, checks)
}

// A route that is withdrawn while the station hangs (the session stays up,
// nothing reads it): the gateways aren't affected, and the station learns of
// the withdrawal once it runs again. The route comes back there, too.
func TestBMPWithdrawalAndStationOutage(t *testing.T) {
	everywhere := func(want int) map[string]func() error {
		checks := map[string]func() error{}
		for _, gw := range []string{"gw-a2", "gw-b1", "gw-c2"} {
			for family, prefix := range map[string]string{"ipv4-vpn": mA.net4, "ipv6-vpn": mA.net6} {
				checks[gw+" "+family] = bmpRoute(gw, "loc-rib", family, prefix, want)
			}
		}
		checks["exits' routes"] = bmpRoute("gw-b1", "post-policy", "ipv4-vpn", mA.net4, 2*want)
		return checks
	}
	waitAll(t, everywhere(1))

	if _, err := lab.Exec("core", "pkill", "-STOP", "bmpstation"); err != nil {
		t.Fatal(err)
	}
	resume := func() { lab.Exec("core", "pkill", "-CONT", "bmpstation") }
	defer resume()
	if err := vtyshConf("m-a", "router bgp 4200000015", "neighbor lan0 shutdown"); err != nil {
		t.Fatal(err)
	}
	restore := func() error { return vtyshConf("m-a", "router bgp 4200000015", "no neighbor lan0 shutdown") }
	defer restore()
	waitFor(t, converge, absent("gw-b1", "ipv4 vpn", mA.net4))
	waitReconciles(t, "gw-b1", 2)
	waitFor(t, converge, healthzSays("gw-b1", 200, "announced"))
	waitFor(t, converge, func() error { return lab.Ping("m-c", mB.v4, 0) })

	resume()
	waitAll(t, everywhere(0))
	if err := restore(); err != nil {
		t.Fatal(err)
	}
	waitAll(t, everywhere(1))
	waitFor(t, converge, func() error { return lab.Ping("m-b", mA.v4, 0) })
}
