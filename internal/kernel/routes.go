package kernel

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"syscall"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// routeProtocol marks the routes open-dci installs itself across the transport
// veth ("proto 157" in ip route), so that it can find and remove stale ones.
const routeProtocol = 157

// VethRoute is a route over one end of the transport veth.
type VethRoute struct {
	Dst   netip.Prefix
	Via   netip.Addr // the other end's link-local address
	Dev   string
	Table int
}

// EnsureVethRoutes installs the routes and removes the ones an earlier
// configuration left on the same devices.
func EnsureVethRoutes(routes []VethRoute) error {
	want := map[string]bool{}
	key := func(table, link int, dst string) string { return fmt.Sprintf("%d %d %s", table, link, dst) }
	var devs []int
	for _, r := range routes {
		l, err := netlink.LinkByName(r.Dev)
		if err != nil {
			return fmt.Errorf("%s: %w", r.Dev, err)
		}
		idx := l.Attrs().Index
		if !slices.Contains(devs, idx) {
			devs = append(devs, idx)
		}
		want[key(r.Table, idx, r.Dst.String())] = true
		_, dst, _ := net.ParseCIDR(r.Dst.String())
		if err := netlink.RouteReplace(&netlink.Route{Dst: dst, Gw: r.Via.AsSlice(), LinkIndex: idx, Table: r.Table, Protocol: routeProtocol}); err != nil {
			return fmt.Errorf("route %s via %s dev %s: %w", r.Dst, r.Via, r.Dev, err)
		}
	}
	have, err := netlink.RouteListFiltered(netlink.FAMILY_V6, &netlink.Route{Table: unix.RT_TABLE_UNSPEC, Protocol: routeProtocol}, netlink.RT_FILTER_TABLE|netlink.RT_FILTER_PROTOCOL)
	if err != nil {
		return err
	}
	for _, r := range have {
		if r.Dst != nil && slices.Contains(devs, r.LinkIndex) && !want[key(r.Table, r.LinkIndex, r.Dst.String())] {
			if err := netlink.RouteDel(&r); err != nil {
				return fmt.Errorf("stale route %s: %w", r.Dst, err)
			}
		}
	}
	return nil
}

// Reachable reports whether the kernel forwards packets for dst, looked up in
// the given VRF ("" = default), over a route inside block (not a default or
// another covering route) with a next hop.
func Reachable(dst netip.Addr, vrf string, block netip.Prefix) bool {
	routes, err := netlink.RouteGetWithOptions(dst.AsSlice(), &netlink.RouteGetOptions{VrfName: vrf, FIBMatch: true})
	if err != nil {
		return false
	}
	return slices.ContainsFunc(routes, func(r netlink.Route) bool { return usable(r, block) })
}

func usable(r netlink.Route, block netip.Prefix) bool {
	if r.Dst == nil || r.Type != unix.RTN_UNICAST {
		return false
	}
	ones, _ := r.Dst.Mask.Size()
	a, ok := netip.AddrFromSlice(r.Dst.IP)
	if !ok || ones < block.Bits() || !block.Contains(a.Unmap()) {
		return false
	}
	return r.LinkIndex > 0 || len(r.MultiPath) > 0
}

// TableRoutes returns the routes of a (tenant VRF) table: per prefix, the
// SIDs it encapsulates to (none for a plain route).
//
// It reads netlink itself: the netlink package only decodes MPLS encapsulation
// in the next hops of a multipath route, not SRv6.
func TableRoutes(table uint32) (map[string][]string, error) {
	out := map[string][]string{}
	for _, family := range []int{netlink.FAMILY_V4, netlink.FAMILY_V6} {
		req := nl.NewNetlinkRequest(unix.RTM_GETROUTE, unix.NLM_F_DUMP)
		msg := nl.NewRtMsg()
		msg.Family = uint8(family)
		req.AddData(msg)
		msgs, err := req.Execute(unix.NETLINK_ROUTE, unix.RTM_NEWROUTE)
		for i := 0; i < 4 && errors.Is(err, netlink.ErrDumpInterrupted); i++ {
			msgs, err = req.Execute(unix.NETLINK_ROUTE, unix.RTM_NEWROUTE)
		}
		if err != nil {
			return nil, err
		}
		for _, m := range msgs {
			r, err := parseRoute(m)
			if err != nil {
				return nil, err
			}
			if r.table != table || r.priority == UnreachableMetric {
				continue
			}
			sids := out[r.dst.String()]
			for _, s := range r.sids {
				if !slices.Contains(sids, s) {
					sids = append(sids, s)
				}
			}
			out[r.dst.String()] = sids
		}
	}
	return out, nil
}

type tableRoute struct {
	table    uint32
	priority int
	dst      netip.Prefix
	sids     []string // first segments, of the route or of its next hops
}

// parseRoute decodes what TableRoutes needs of an RTM_NEWROUTE message.
func parseRoute(m []byte) (tableRoute, error) {
	msg := nl.DeserializeRtMsg(m)
	r := tableRoute{table: uint32(msg.Table)}
	dst := netip.IPv4Unspecified()
	if msg.Family == unix.AF_INET6 {
		dst = netip.IPv6Unspecified()
	}
	attrs, err := nl.ParseRouteAttr(m[msg.Len():])
	if err != nil {
		return r, err
	}
	native := nl.NativeEndian()
	for _, a := range attrs {
		switch a.Attr.Type {
		case unix.RTA_TABLE:
			r.table = native.Uint32(a.Value)
		case unix.RTA_PRIORITY:
			r.priority = int(native.Uint32(a.Value))
		case unix.RTA_DST:
			if d, ok := netip.AddrFromSlice(a.Value); ok {
				dst = d
			}
		case unix.RTA_MULTIPATH:
			for rest := a.Value; len(rest) >= unix.SizeofRtNexthop; {
				n := int(nl.DeserializeRtNexthop(rest).RtNexthop.Len)
				if n < unix.SizeofRtNexthop || n > len(rest) {
					return r, fmt.Errorf("malformed multipath route")
				}
				nh, err := nl.ParseRouteAttr(rest[unix.SizeofRtNexthop:n])
				if err != nil {
					return r, err
				}
				r.sids = append(r.sids, seg6SIDs(nh)...)
				rest = rest[min((n+3)&^3, len(rest)):]
			}
		}
	}
	r.sids = append(r.sids, seg6SIDs(attrs)...)
	r.dst = netip.PrefixFrom(dst, int(msg.Dst_len))
	return r, nil
}

// seg6SIDs returns the first segment of the seg6 encapsulation among the
// attributes of a route or a next hop, if any.
func seg6SIDs(attrs []syscall.NetlinkRouteAttr) []string {
	var typ uint16
	var encap []byte
	for _, a := range attrs {
		switch a.Attr.Type &^ unix.NLA_F_NESTED {
		case unix.RTA_ENCAP_TYPE:
			typ = nl.NativeEndian().Uint16(a.Value)
		case unix.RTA_ENCAP:
			encap = a.Value
		}
	}
	if typ != nl.LWTUNNEL_ENCAP_SEG6 {
		return nil
	}
	var e netlink.SEG6Encap
	if e.Decode(encap) != nil || len(e.Segments) == 0 {
		return nil
	}
	return []string{e.Segments[0].String()}
}
