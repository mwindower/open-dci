package gateway

import (
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/mwindower/open-dci/internal/config"
	"github.com/mwindower/open-dci/internal/zebra"
)

// ownWeight is the weight of routes the gateway originates itself.
const ownWeight = 32768

// evpnRoute is an entry of "show bgp evpn".
type evpnRoute struct {
	RD      string `json:"route_distinguisher"`
	Type    int    `json:"route_type"`
	Prefix  string `json:"prefix"` // "[5]:[0]:[32]:[10.0.32.10]"
	Best    bool   `json:"best"`
	NextHop string `json:"next_hop"`
	Weight  int    `json:"weight"`
	ASPath  string `json:"as_path"`
	ExtComm string `json:"extended_communities"` // "RT:59925:4011 ET:8 …"
}

// ipPrefix returns the prefix of a type-5 route.
func (r evpnRoute) ipPrefix() (netip.Prefix, bool) {
	f := strings.Split(strings.Trim(r.Prefix, "[]"), "]:[")
	if r.Type != 5 || len(f) != 4 {
		return netip.Prefix{}, false
	}
	p, err := netip.ParsePrefix(f[3] + "/" + f[2])
	return p, err == nil
}

func (r evpnRoute) rts() []string {
	var out []string
	for _, c := range strings.Fields(r.ExtComm) {
		if rt, ok := strings.CutPrefix(c, "RT:"); ok {
			out = append(out, rt)
		}
	}
	return out
}

// fabricState is what the gateway learns from the fabric's type-5 routes
// (those it received, not its own) about its networks.
type fabricState struct {
	// Aggregates: the active ones (zebra.AggregateKey)
	Aggregates map[string]bool
	// RTs: the route targets in use per VNI, sorted
	RTs map[uint32][]string
}

func (f fabricState) equal(o fabricState) bool {
	return maps.Equal(f.Aggregates, o.Aggregates) && maps.EqualFunc(f.RTs, o.RTs, slices.Equal[[]string])
}

// An aggregate is announced while the own partition has hosts in its range:
// more specific type-5 routes of the network's VNI from the fabric. Routes of
// remote partitions never count; they come from the VPN.
//
// An auto-derived route target carries the ASN of the leaf that announced the
// route. The fabric's leaves import by the VNI alone; zebra-rs imports by the
// exact route target, so the gateway lists the ones it sees.
func parseFabric(networks []config.Network, routes []evpnRoute) fabricState {
	f := fabricState{Aggregates: map[string]bool{}, RTs: map[uint32][]string{}}
	aggs := map[uint32]map[string]netip.Prefix{}
	for _, n := range networks {
		v4, v6 := n.AggregatePrefixes()
		aggs[n.VNI] = map[string]netip.Prefix{}
		for _, p := range append(v4, v6...) {
			aggs[n.VNI][zebra.AggregateKey(n.VRF, p)] = p
			f.Aggregates[zebra.AggregateKey(n.VRF, p)] = false
		}
	}
	for _, r := range routes {
		p, ok := r.ipPrefix()
		if !ok || r.Weight == ownWeight {
			continue
		}
		for _, rt := range r.rts() {
			vni, ok := rtVNI(rt)
			if _, known := aggs[vni]; !ok || !known {
				continue
			}
			if !slices.Contains(f.RTs[vni], rt) {
				f.RTs[vni] = append(f.RTs[vni], rt)
			}
			for key, a := range aggs[vni] {
				if p.Bits() > a.Bits() && a.Contains(p.Addr()) {
					f.Aggregates[key] = true
				}
			}
		}
	}
	for _, rts := range f.RTs {
		slices.Sort(rts)
	}
	return f
}

// rtVNI is the VNI in an auto-derived route target (its local part).
func rtVNI(rt string) (uint32, bool) {
	_, local, ok := strings.Cut(rt, ":")
	v, err := strconv.ParseUint(local, 10, 32)
	return uint32(v), ok && err == nil
}

// readFabric evaluates the EVPN table. A failed query keeps the last state:
// it is no reason to withdraw an aggregate, nor to announce one.
func (g *Gateway) readFabric() fabricState {
	var routes []evpnRoute
	if err := g.Zebra.ShowJSON("show bgp evpn", &routes); err != nil {
		return g.fabric
	}
	return parseFabric(g.Config.Networks, routes)
}

// stickyRTs adds the route targets a VRF imports already to the ones seen now:
// a leaf that is gone for a moment comes back with its route target, and
// importing one that nobody uses costs nothing.
func stickyRTs(networks []config.Network, seen map[uint32][]string, imported map[string][]string) map[uint32][]string {
	out := map[uint32][]string{}
	for _, n := range networks {
		rts := slices.Clone(seen[n.VNI])
		for _, rt := range imported[n.VRF] {
			if vni, ok := rtVNI(rt); ok && vni == n.VNI {
				rts = append(rts, rt)
			}
		}
		slices.Sort(rts)
		out[n.VNI] = slices.Compact(rts)
	}
	return out
}
