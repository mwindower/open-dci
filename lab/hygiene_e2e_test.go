//go:build e2e

package lab

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// What the gateways announce into their fabric is clean: the type-5 routes
// of remote prefixes carry the partition's L3VNI route target, the gateway's
// router MAC and the partition's site of origin, but none of the extended
// communities the routes brought from the VPN. EVPN imports auto route
// targets by their local part (the VNI), so a leaked DCI RT 65535:N would
// land in any VRF with VNI N.

// partition is a fabric with its leaf and the site of origin of its gateway
// pair (default <asn>:<locator node>).
type partition struct {
	leaf, soo string
	tenants   []machine
}

var partitions = []partition{
	{"leaf-a", "4200000016:10", []machine{mA, mA2}},
	{"leaf-b", "4200000026:11", []machine{mB, mB2}},
	{"leaf-c", "4200000036:12", []machine{mC, mC2}},
}

// type5Communities returns the extended communities of every path a node has
// for a type-5 prefix ("10.0.32.0/24").
func type5Communities(node, prefix string) ([]string, error) {
	addr, plen, _ := strings.Cut(prefix, "/")
	var top map[string]json.RawMessage
	if err := lab.VtyshJSON(node, "show bgp l2vpn evpn route type prefix", &top); err != nil {
		return nil, err
	}
	var out []string
	for _, raw := range top {
		var block map[string]json.RawMessage
		if json.Unmarshal(raw, &block) != nil {
			continue
		}
		var r struct {
			Paths [][]struct {
				Ext struct {
					String string `json:"string"`
				} `json:"extendedCommunity"`
			} `json:"paths"`
		}
		if json.Unmarshal(block["[5]:[0]:["+plen+"]:["+addr+"]"], &r) != nil {
			continue
		}
		for _, ps := range r.Paths {
			for _, p := range ps {
				out = append(out, p.Ext.String)
			}
		}
	}
	return out, nil
}

func TestType5Hygiene(t *testing.T) {
	for _, p := range partitions {
		for _, local := range p.tenants {
			for _, f := range flows {
				if f[0].name != local.name {
					continue
				}
				remote := f[1]
				t.Run(p.leaf+"/"+remote.net4, func(t *testing.T) {
					t.Parallel()
					waitFor(t, converge, func() error {
						comms, err := type5Communities(p.leaf, remote.net4)
						if err != nil {
							return err
						}
						if len(comms) == 0 {
							return fmt.Errorf("%s: no type-5 route for %s", p.leaf, remote.net4)
						}
						for _, c := range comms {
							for _, ec := range strings.Fields(c) {
								rt, isRT := strings.CutPrefix(ec, "RT:")
								switch {
								case strings.HasPrefix(ec, "RT:65535:"):
									return fmt.Errorf("%s: DCI route target in %s: %s", p.leaf, remote.net4, c)
								case isRT && !strings.HasSuffix(rt, ":"+local.vni):
									return fmt.Errorf("%s: foreign route target in %s: %s", p.leaf, remote.net4, c)
								}
							}
							if !strings.Contains(" "+c+" ", " SoO:"+p.soo+" ") {
								return fmt.Errorf("%s: %s lacks SoO:%s: %s", p.leaf, remote.net4, p.soo, c)
							}
						}
						return nil
					})
				})
			}
		}
	}
}

// A route carrying the partition's site of origin is one the gateways
// themselves announced into the fabric. When it comes back from there (here:
// leaf-a marks a route of m-a that way), they don't take it, so it never gets
// near the VPN. Without the mark, they do.
func TestSiteOfOriginNotImported(t *testing.T) {
	const stray = "10.99.3.1/32"
	table := "vrf " + mA.vrf + " ipv4 unicast"
	if _, err := lab.Exec("m-a", "ip", "addr", "add", stray, "dev", "lo"); err != nil {
		t.Fatal(err)
	}
	defer lab.Exec("m-a", "ip", "addr", "del", stray, "dev", "lo")
	for _, gw := range pairA {
		waitFor(t, converge, present(gw, table, stray))
	}

	advertise := []string{"router bgp 4200000011 vrf " + mA.vrf, "address-family l2vpn evpn"}
	if err := vtyshConf("leaf-a", append([]string{
		"ip prefix-list E2E-SOO seq 5 permit " + stray,
		"route-map E2E-SOO permit 10", "match ip address prefix-list E2E-SOO", "set extcommunity soo 4200000016:10", "exit",
		"route-map E2E-SOO permit 20", "exit"},
		append(advertise, "advertise ipv4 unicast route-map E2E-SOO")...)...); err != nil {
		t.Fatal(err)
	}
	unmark := func() error {
		return vtyshConf("leaf-a", append(append([]string{}, advertise...), "advertise ipv4 unicast", "exit", "exit",
			"no route-map E2E-SOO", "no ip prefix-list E2E-SOO")...)
	}
	defer unmark()
	waitFor(t, converge, func() error { // the exit passes it on, with the mark
		comms, err := type5Communities("exit-a1", stray)
		if err != nil || len(comms) == 0 || !strings.Contains(comms[0], "SoO:4200000016:10") {
			return fmt.Errorf("exit-a1: %s not marked: %v %q", stray, err, comms)
		}
		return nil
	})
	for _, gw := range pairA {
		waitFor(t, converge, absent(gw, table, stray))
		waitFor(t, converge, present(gw, table, mA.v4+"/32")) // everything else stays
	}
	waitFor(t, converge, func() error { return lab.Ping("m-b", mA.v4, 0) })

	if err := unmark(); err != nil {
		t.Fatal(err)
	}
	for _, gw := range pairA {
		waitFor(t, converge, present(gw, table, stray))
	}
}
