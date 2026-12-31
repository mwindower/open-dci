package gateway

import (
	"net/netip"
	"testing"
)

func TestTransportVerdict(t *testing.T) {
	a, b := netip.MustParseAddr("fd00:dc1:a:f8d::"), netip.MustParseAddr("fd00:dc1:c:1393::")
	for _, c := range []struct {
		name string
		r    map[netip.Addr]bool
		want bool
	}{
		{"no remote routes yet", nil, true},
		{"all reachable", map[netip.Addr]bool{a: true, b: true}, true},
		{"one partition unreachable", map[netip.Addr]bool{a: false, b: true}, true},
		{"none reachable", map[netip.Addr]bool{a: false, b: false}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := transportVerdict(c.r)
			if h.OK != c.want || !h.OK && h.Reason == "" {
				t.Fatalf("%+v, want OK=%v", h, c.want)
			}
		})
	}
}
