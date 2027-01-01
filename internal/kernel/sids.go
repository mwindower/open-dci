package kernel

import (
	"net"
	"net/netip"
	"slices"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// EncapSIDs returns the SIDs the routes of a (tenant VRF) table encapsulate
// to, without duplicates.
func EncapSIDs(table uint32) ([]netip.Addr, error) {
	routes, err := TableRoutes(table)
	if err != nil {
		return nil, err
	}
	var out []netip.Addr
	for _, sids := range routes {
		for _, s := range sids {
			if a, err := netip.ParseAddr(s); err == nil && !slices.Contains(out, a) {
				out = append(out, a)
			}
		}
	}
	slices.SortFunc(out, netip.Addr.Compare)
	return out, nil
}

// LocalSIDInstalled reports whether the main table has an seg6local route
// (e.g. End.DT46) for the SID.
func LocalSIDInstalled(sid netip.Addr) bool {
	dst := &net.IPNet{IP: sid.AsSlice(), Mask: net.CIDRMask(128, 128)}
	routes, err := netlink.RouteListFiltered(netlink.FAMILY_V6, &netlink.Route{Table: unix.RT_TABLE_MAIN, Dst: dst}, netlink.RT_FILTER_TABLE|netlink.RT_FILTER_DST)
	if err != nil {
		return false
	}
	for _, r := range routes {
		if _, ok := r.Encap.(*netlink.SEG6LocalEncap); ok {
			return true
		}
	}
	return false
}
