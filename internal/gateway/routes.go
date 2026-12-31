package gateway

import (
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/mwindower/open-dci/internal/config"
)

// Routes lists a network's prefixes (status --routes): what the tenant VRF
// holds from the own partition and from the remote ones, and the EVPN type-5
// routes of its L3VNI.
type Routes struct {
	// Local: prefixes from the own partition (EVPN) and the own aggregates
	Local []LocalRoute
	// Remote: prefixes imported from other partitions via the VPN
	Remote []RemoteRoute
	// EVPN: the L3VNI's type-5 routes, received from the fabric or advertised
	// into it by this gateway
	EVPN []EVPNRoute
}

type LocalRoute struct {
	Prefix  string
	NextHop string `json:",omitempty"` // the VTEP; "" for the gateway's own routes
	ASPath  string `json:",omitempty"`
	// Aggregate: one of networks[].aggregates, announced by this gateway
	Aggregate bool `json:",omitempty"`
	// Exported: in the VPN under the network's RD
	Exported bool
	// Installed: the VRF's kernel table has a route for the prefix
	Installed bool
}

type RemoteRoute struct {
	Prefix string
	// SIDs the kernel route encapsulates to
	SIDs   []string
	ASPath string
	// Paths: VPN paths to the prefix (via both exits, from both gateways of
	// the remote pair)
	Paths     int
	Installed bool
}

type EVPNRoute struct {
	// Advertised by this gateway (the L3VNI's RD); received from the fabric otherwise
	Advertised bool
	RD         string
	Prefix     string
	NextHop    string // the VTEP
	ASPath     string `json:",omitempty"`
	RTs        []string
	Paths      int
}

// SelectNetworks returns the networks a status --routes argument names:
// "all", a VRF name or a VNI.
func SelectNetworks(c *config.Config, sel string) ([]config.Network, error) {
	if sel == "" {
		return nil, nil
	}
	if sel == "all" {
		return c.Networks, nil
	}
	for _, n := range c.Networks {
		if n.VRF == sel || strconv.FormatUint(uint64(n.VNI), 10) == sel {
			return []config.Network{n}, nil
		}
	}
	return nil, fmt.Errorf("no network with VRF or VNI %q", sel)
}

// networkRoutes sorts a network's routes. bgp holds the VRF's BGP tables of both
// address families, installed the prefixes in its kernel table with their SIDs,
// evpn the whole EVPN table.
func networkRoutes(n config.Network, asn uint32, bgp []vrfRoute, installed map[string][]string, evpn []evpnRoute) *Routes {
	aggregates := map[string]bool{}
	v4, v6 := n.AggregatePrefixes()
	for _, p := range append(v4, v6...) {
		aggregates[p.String()] = true
	}
	byPrefix := map[string][]vrfRoute{}
	for _, r := range bgp {
		byPrefix[r.Prefix] = append(byPrefix[r.Prefix], r)
	}
	r := &Routes{}
	for prefix, paths := range byPrefix {
		// the path in use: a best one, local before remote (see tallyRoutes)
		i := slices.IndexFunc(paths, func(p vrfRoute) bool { return p.Best && !p.remote(asn) })
		if i < 0 {
			i = slices.IndexFunc(paths, func(p vrfRoute) bool { return p.Best })
		}
		p := paths[max(i, 0)]
		sids, ok := installed[prefix]
		if p.remote(asn) {
			r.Remote = append(r.Remote, RemoteRoute{Prefix: prefix, SIDs: sids, ASPath: asPlain(p.ASPath), Paths: len(paths), Installed: ok})
			continue
		}
		own := p.Weight == ownWeight
		lr := LocalRoute{Prefix: prefix, Aggregate: own && aggregates[prefix], Exported: exported(n, prefix), ASPath: asPlain(p.ASPath), Installed: ok}
		if !own {
			lr.NextHop = p.NextHop
		}
		r.Local = append(r.Local, lr)
	}
	r.EVPN = evpnRoutes(evpn, n.VNI)
	sortRoutes(r)
	return r
}

// exported: the outbound policy lets a local prefix into the VPN. zebra-rs's
// VPN table also holds what the policy keeps from the peers.
func exported(n config.Network, prefix string) bool {
	p, err := netip.ParsePrefix(prefix)
	if err != nil {
		return false
	}
	if p.Bits() == 0 && n.DefaultRoute == config.DefaultExport {
		return true
	}
	v4, v6 := n.PrefixRules()
	return slices.ContainsFunc(append(v4, v6...), func(r config.PrefixRule) bool { return r.Matches(p) })
}

// asPlain rewrites an AS path from zebra-rs's asdot notation (64086.59928).
func asPlain(path string) string {
	f := strings.Fields(path)
	for i, as := range f {
		hi, lo, ok := strings.Cut(as, ".")
		h, err1 := strconv.ParseUint(hi, 10, 16)
		l, err2 := strconv.ParseUint(lo, 10, 16)
		if ok && err1 == nil && err2 == nil {
			f[i] = strconv.FormatUint(h<<16|l, 10)
		}
	}
	return strings.Join(f, " ")
}

// evpnRoutes picks the type-5 routes of an L3VNI from the EVPN table, by the
// VNI in their route targets.
func evpnRoutes(t []evpnRoute, vni uint32) []EVPNRoute {
	type key struct{ rd, prefix string }
	index := map[key]int{}
	var out []EVPNRoute
	for _, r := range t {
		p, ok := r.ipPrefix()
		rts := r.rts()
		if !ok || !slices.ContainsFunc(rts, func(rt string) bool { v, ok := rtVNI(rt); return ok && v == vni }) {
			continue
		}
		k := key{r.RD, p.String()}
		i, seen := index[k]
		if !seen {
			i = len(out)
			index[k] = i
			out = append(out, EVPNRoute{})
		}
		paths := out[i].Paths + 1
		if !seen || r.Best {
			out[i] = EVPNRoute{Advertised: r.Weight == ownWeight, RD: r.RD, Prefix: p.String(), NextHop: r.NextHop, ASPath: asPlain(r.ASPath), RTs: rts}
		}
		out[i].Paths = paths
	}
	return out
}

func sortRoutes(r *Routes) {
	byPrefix := func(a, b string) int {
		pa, ea := netip.ParsePrefix(a)
		pb, eb := netip.ParsePrefix(b)
		if ea != nil || eb != nil {
			return strings.Compare(a, b)
		}
		if pa.Addr().Is4() != pb.Addr().Is4() {
			if pa.Addr().Is4() {
				return -1
			}
			return 1
		}
		if c := pa.Addr().Compare(pb.Addr()); c != 0 {
			return c
		}
		return pa.Bits() - pb.Bits()
	}
	slices.SortFunc(r.Local, func(a, b LocalRoute) int { return byPrefix(a.Prefix, b.Prefix) })
	slices.SortFunc(r.Remote, func(a, b RemoteRoute) int { return byPrefix(a.Prefix, b.Prefix) })
	slices.SortFunc(r.EVPN, func(a, b EVPNRoute) int {
		if a.Advertised != b.Advertised {
			if a.Advertised {
				return 1
			}
			return -1
		}
		if c := byPrefix(a.Prefix, b.Prefix); c != 0 {
			return c
		}
		return strings.Compare(a.RD, b.RD)
	})
}
