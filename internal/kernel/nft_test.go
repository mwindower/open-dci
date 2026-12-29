package kernel

import (
	"bytes"
	"net/netip"
	"testing"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
)

func TestDropRuleString(t *testing.T) {
	r := DropRule{IifPrefix: "dcibr", SaddrNot: []netip.Prefix{netip.MustParsePrefix("fd00:dc1::/32")}, Daddr: netip.MustParsePrefix("fd00:dc1:a::/48")}
	if got, want := r.String(), `ip6 daddr fd00:dc1:a::/48 ip6 saddr != fd00:dc1::/32 iifname "dcibr*" drop`; got != want {
		t.Fatalf("got %s", got)
	}
	if m := maskBytes(33); m[3] != 0xff || m[4] != 0x80 || m[5] != 0 {
		t.Fatalf("mask %x", m)
	}
	v4 := DropRule{ExceptIif: []string{"lo"}, Daddr: netip.MustParsePrefix("10.0.1.16/32"), UDPDport: 4789,
		SaddrNot: []netip.Prefix{netip.MustParsePrefix("10.0.1.0/24"), netip.MustParsePrefix("10.0.2.0/24")}}
	if got, want := v4.String(), `ip daddr 10.0.1.16/32 ip saddr != 10.0.1.0/24 ip saddr != 10.0.2.0/24 udp dport 4789 iifname != "lo" drop`; got != want || !v4.IPv4() || r.IPv4() {
		t.Fatalf("got %s", got)
	}
	if e := v4.exprs(); len(e) != 3*2+4+2+2 { // byte-aligned prefixes need no mask
		t.Fatalf("%d expressions", len(e))
	}
	// the kernel must check in the order String shows: addresses first, names last
	for _, r := range []DropRule{r, v4} {
		e := r.exprs()
		if p, ok := e[0].(*expr.Payload); !ok || p.Offset != map[bool]uint32{true: 16, false: 24}[r.IPv4()] {
			t.Errorf("%s: starts with %+v, want the destination address", r, e[0])
		}
		if m, ok := e[len(e)-4].(*expr.Meta); !ok || m.Key != expr.MetaKeyIIFNAME {
			t.Errorf("%s: ends with %+v, want the interface name", r, e[len(e)-4])
		}
	}
	if filterDigest([]DropRule{r}, nil) == filterDigest([]DropRule{r, r}, nil) || filterDigest([]DropRule{r}, nil) == filterDigest([]DropRule{r}, []uint32{7}) {
		t.Fatal("digest must change with the rules and the skipped interfaces")
	}
}

// An address matches the prefix's expressions exactly if the prefix contains it.
func TestPrefixMatch(t *testing.T) {
	for _, c := range []struct {
		prefix  string
		loadLen uint32
		addrs   []string
	}{
		{"fd00:dc1::/32", 4, []string{"fd00:dc1::1", "fd00:dc1:ffff::", "fd00:dc2::1", "fd00:dc0::1", "2001:db8::1"}},
		{"fd00:dc1:a::/48", 6, []string{"fd00:dc1:a:1::", "fd00:dc1:b::", "fd00:dc1:1a::"}},
		{"fe80::/10", 2, []string{"fe80::1", "febf::1", "fec0::1", "fd80::1"}},
		{"fd00:dc1:ff::a1/128", 16, []string{"fd00:dc1:ff::a1", "fd00:dc1:ff::a2"}},
		{"::/0", 1, []string{"::1", "fe80::1"}},
		{"10.0.0.0/24", 3, []string{"10.0.0.255", "10.0.1.0"}},
		{"10.0.0.128/25", 4, []string{"10.0.0.127", "10.0.0.128", "10.0.1.128"}},
		{"0.0.0.0/0", 1, []string{"10.0.0.1"}},
	} {
		p := netip.MustParsePrefix(c.prefix)
		e := DropRule{Daddr: p}.exprs()
		load := e[0].(*expr.Payload)
		if load.Len != c.loadLen {
			t.Errorf("%s: loads %d bytes, want %d", p, load.Len, c.loadLen)
		}
		for _, a := range c.addrs {
			addr := netip.MustParseAddr(a)
			reg := bytes.Clone(addr.AsSlice()[:load.Len])
			got := false
			for _, x := range e[1:] {
				switch x := x.(type) {
				case *expr.Bitwise:
					reg = and(reg, x.Mask)
				case *expr.Cmp:
					got = bytes.Equal(reg, x.Data)
				}
			}
			if got != p.Contains(addr) {
				t.Errorf("%s matches %s: %v", p, a, got)
			}
		}
	}
}

// A skip rule isn't one of the filter's rules in status and metrics.
func TestCountersWithoutSkip(t *testing.T) {
	got := counters([]*nftables.Rule{
		{UserData: []byte("abc skip"), Exprs: skipExprs(7)},
		{UserData: []byte("abc x"), Exprs: []expr.Any{&expr.Counter{Packets: 3}}},
	})
	if len(got) != 1 || got[0] != (FilterCounter{Name: "x", Packets: 3}) {
		t.Fatalf("%+v", got)
	}
}
