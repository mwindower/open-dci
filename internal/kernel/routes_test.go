package kernel

import (
	"net"
	"net/netip"
	"testing"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

func TestUsable(t *testing.T) {
	block := netip.MustParsePrefix("fd00:dc1::/32")
	route := func(dst string, typ, link int) netlink.Route {
		_, n, err := net.ParseCIDR(dst)
		if err != nil {
			t.Fatal(err)
		}
		return netlink.Route{Dst: n, Type: typ, LinkIndex: link}
	}
	multi := route("fd00:dc1:b::/48", unix.RTN_UNICAST, 0)
	multi.MultiPath = []*netlink.NexthopInfo{{LinkIndex: 3}, {LinkIndex: 4}}
	for _, c := range []struct {
		name string
		r    netlink.Route
		want bool
	}{
		{"locator", route("fd00:dc1:b::/48", unix.RTN_UNICAST, 3), true},
		{"ECMP", multi, true},
		{"the whole block (DCI network)", route("fd00:dc1::/32", unix.RTN_UNICAST, 3), true},
		{"default route", route("::/0", unix.RTN_UNICAST, 3), false},
		{"covering route", route("fd00::/8", unix.RTN_UNICAST, 3), false},
		{"blackhole", route("fd00:dc1:b::/48", unix.RTN_BLACKHOLE, 1), false},
		{"no destination", netlink.Route{Type: unix.RTN_UNICAST, LinkIndex: 3}, false},
	} {
		if got := usable(c.r, block); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

// A tenant route as the kernel dumps it: two next hops (one per exit), both
// encapsulating to the remote pair's SID, or a single one.
func TestParseRoute(t *testing.T) {
	sid := net.ParseIP("fd00:dc1:b:fab::")
	enc, err := (&netlink.SEG6Encap{Mode: nl.SEG6_IPTUN_MODE_ENCAP, Segments: []net.IP{sid}}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	attr := func(typ int, v []byte) []byte { return nl.NewRtAttr(typ, v).Serialize() }
	seg6 := append(attr(unix.RTA_ENCAP_TYPE, nl.Uint16Attr(nl.LWTUNNEL_ENCAP_SEG6)), attr(unix.RTA_ENCAP, enc)...)
	nexthop := func(ifindex int32) []byte {
		b := (&nl.RtNexthop{RtNexthop: unix.RtNexthop{Ifindex: ifindex}}).Serialize()
		nl.NativeEndian().PutUint16(b, uint16(len(b)+len(seg6))) // rtnh_len
		return append(b, seg6...)
	}
	header := func() []byte {
		m := nl.NewRtMsg()
		m.Family, m.Dst_len, m.Table = unix.AF_INET, 24, unix.RT_TABLE_COMPAT
		b := append(m.Serialize(), attr(unix.RTA_TABLE, nl.Uint32Attr(4011))...)
		return append(b, attr(unix.RTA_DST, []byte{10, 0, 16, 0})...)
	}
	for name, c := range map[string]struct {
		attrs []byte
		want  int
	}{
		"ecmp":   {attr(unix.RTA_MULTIPATH, append(nexthop(2), nexthop(3)...)), 2},
		"single": {seg6, 1},
		"plain":  {attr(unix.RTA_OIF, nl.Uint32Attr(2)), 0},
	} {
		r, err := parseRoute(append(header(), c.attrs...))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if r.table != 4011 || r.dst.String() != "10.0.16.0/24" || len(r.sids) != c.want {
			t.Errorf("%s: %+v", name, r)
		}
		for _, s := range r.sids {
			if s != sid.String() {
				t.Errorf("%s: SID %s", name, s)
			}
		}
	}
}
