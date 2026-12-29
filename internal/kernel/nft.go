package kernel

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"net/netip"
	"strings"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// DropRule drops packets in the prerouting hook, i.e. packets as they
// arrive, before any routing, SRv6 or VXLAN processing. All set fields must
// match. The addresses decide the family: IPv6 (table "ip6"), or IPv4 (table
// "ip"); a rule doesn't mix them.
type DropRule struct {
	Name      string       // shown in status, stored as the rule's user data
	IifPrefix string       // incoming interface name prefix ("dcibr"), "" = any
	ExceptIif []string     // exact incoming interface names that never match ("lo")
	Daddr     netip.Prefix // destination inside, zero = any
	Saddr     netip.Prefix // source inside, zero = any
	// SaddrNot: the source is outside all of them (sources inside one are
	// exempt); empty = any
	SaddrNot []netip.Prefix
	UDPDport uint16 // UDP destination port, 0 = any protocol
}

// IPv4 reports whether the rule matches IPv4 packets.
func (r DropRule) IPv4() bool {
	for _, p := range append([]netip.Prefix{r.Daddr, r.Saddr}, r.SaddrNot...) {
		if p.IsValid() {
			return p.Addr().Is4()
		}
	}
	return false
}

// String renders the rule like nft, with the conditions in the order the kernel
// checks them (exprs). filterDigest is made from it, so a changed order also
// replaces the rules of a running gateway.
func (r DropRule) String() string {
	var f []string
	ip := "ip6"
	if r.IPv4() {
		ip = "ip"
	}
	if r.Saddr.IsValid() {
		f = append(f, ip+" saddr "+r.Saddr.String())
	}
	if r.Daddr.IsValid() {
		f = append(f, ip+" daddr "+r.Daddr.String())
	}
	for _, p := range r.SaddrNot {
		f = append(f, ip+" saddr != "+p.String())
	}
	if r.UDPDport != 0 {
		f = append(f, fmt.Sprintf("udp dport %d", r.UDPDport))
	}
	if r.IifPrefix != "" {
		f = append(f, fmt.Sprintf("iifname %q", r.IifPrefix+"*"))
	}
	for _, n := range r.ExceptIif {
		f = append(f, fmt.Sprintf("iifname != %q", n))
	}
	return strings.Join(append(f, "drop"), " ")
}

// FilterCounter is a rule's name and the packets it dropped.
type FilterCounter struct {
	Name    string
	Packets uint64
}

// EnsureFilter makes the tables (ip6 and ip, both named table) exist with
// exactly the given drop rules in a prerouting chain. The rules carry a
// digest of the table's whole set, so an unchanged filter is left alone (and
// keeps its counters); a changed one is replaced in one atomic transaction.
// No rules of a family deletes its table.
//
// IPv6 packets arriving on one of the skip interfaces aren't checked: the
// caller vouches that the rules can't drop anything there that isn't checked
// elsewhere. This only saves time, so it fails safe: the interfaces are matched
// by index, and while one doesn't exist, or was recreated since the last call,
// its packets pass all rules.
func EnsureFilter(table string, rules []DropRule, skip ...string) error {
	var v4, v6 []DropRule
	for _, r := range rules {
		if r.IPv4() {
			v4 = append(v4, r)
		} else {
			v6 = append(v6, r)
		}
	}
	if err := ensureFilter(table, nftables.TableFamilyIPv6, v6, ifindexes(skip)); err != nil {
		return err
	}
	return ensureFilter(table, nftables.TableFamilyIPv4, v4, nil)
}

// ifindexes returns the indexes of those interfaces that exist.
func ifindexes(names []string) []uint32 {
	var out []uint32
	for _, n := range names {
		if l, err := netlink.LinkByName(n); err == nil {
			out = append(out, uint32(l.Attrs().Index))
		}
	}
	return out
}

// skipExprs builds: iif index accept.
func skipExprs(index uint32) []expr.Any {
	return []expr.Any{
		&expr.Meta{Key: expr.MetaKeyIIF, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binary.NativeEndian.AppendUint32(nil, index)},
		&expr.Verdict{Kind: expr.VerdictAccept},
	}
}

func ensureFilter(table string, family nftables.TableFamily, rules []DropRule, skip []uint32) error {
	c, err := nftables.New()
	if err != nil {
		return err
	}
	digest := filterDigest(rules, skip)
	t := &nftables.Table{Name: table, Family: family}
	if cur, err := currentDigest(c, t); err == nil && cur == digest && len(rules) > 0 {
		return nil
	}
	if tables, err := c.ListTablesOfFamily(family); err == nil {
		for _, x := range tables {
			if x.Name == table {
				c.DelTable(t)
			}
		}
	}
	if len(rules) > 0 {
		c.AddTable(t)
		policy := nftables.ChainPolicyAccept
		ch := c.AddChain(&nftables.Chain{
			Name: "prerouting", Table: t, Type: nftables.ChainTypeFilter,
			Hooknum: nftables.ChainHookPrerouting, Priority: nftables.ChainPriorityRaw, Policy: &policy,
		})
		for _, i := range skip {
			c.AddRule(&nftables.Rule{Table: t, Chain: ch, Exprs: skipExprs(i), UserData: []byte(digest + " skip")})
		}
		for _, r := range rules {
			c.AddRule(&nftables.Rule{Table: t, Chain: ch, Exprs: r.exprs(), UserData: []byte(digest + " " + r.Name)})
		}
	}
	if err := c.Flush(); err != nil {
		return fmt.Errorf("nftables %s: %w", table, err)
	}
	return nil
}

// FilterCounters returns the drop counters of the tables' rules (ip6, then
// ip; a missing ip table has no rules).
func FilterCounters(table string) ([]FilterCounter, error) {
	c, err := nftables.New()
	if err != nil {
		return nil, err
	}
	var out []FilterCounter
	for _, family := range []nftables.TableFamily{nftables.TableFamilyIPv6, nftables.TableFamilyIPv4} {
		t := &nftables.Table{Name: table, Family: family}
		rules, err := c.GetRules(t, &nftables.Chain{Name: "prerouting", Table: t})
		if err != nil {
			if family == nftables.TableFamilyIPv4 {
				break
			}
			return nil, err
		}
		out = append(out, counters(rules)...)
	}
	return out, nil
}

func counters(rules []*nftables.Rule) []FilterCounter {
	var out []FilterCounter
	for _, r := range rules {
		fc := FilterCounter{Name: string(r.UserData)}
		if _, name, ok := strings.Cut(fc.Name, " "); ok {
			fc.Name = name
		}
		drops := false // a skip rule has no counter
		for _, e := range r.Exprs {
			if cnt, ok := e.(*expr.Counter); ok {
				fc.Packets, drops = cnt.Packets, true
			}
		}
		if drops {
			out = append(out, fc)
		}
	}
	return out
}

// filterFormat is part of the digest. Increase it when the same rules are
// translated differently (exprs), so that running gateways get them.
const filterFormat = 2

func filterDigest(rules []DropRule, skip []uint32) string {
	h := sha256.New()
	fmt.Fprintf(h, "%d|%v\n", filterFormat, skip)
	for _, r := range rules {
		fmt.Fprintf(h, "%s|%s\n", r.Name, r)
	}
	return fmt.Sprintf("%x", h.Sum(nil))[:16]
}

func currentDigest(c *nftables.Conn, t *nftables.Table) (string, error) {
	rules, err := c.GetRules(t, &nftables.Chain{Name: "prerouting", Table: t})
	if err != nil || len(rules) == 0 {
		return "", fmt.Errorf("no rules")
	}
	d, _, _ := strings.Cut(string(rules[0].UserData), " ")
	return d, nil
}

// exprs builds: [saddr/daddr prefix matches] [udp dport] [iifname] counter drop.
// Every packet passes the rules, several times in DCI network mode, and a rule
// ends at its first condition that doesn't match. So the order matters for the
// throughput: first the address the rule is about, which rules out most
// packets, last the interface names, which are the most expensive to compare
// and (being mostly exceptions) match almost always.
func (r DropRule) exprs() []expr.Any {
	var e []expr.Any
	match := func(offset uint32, p netip.Prefix, op expr.CmpOp) []expr.Any {
		// only the bytes the prefix covers, masked only if it ends within one
		n := max(1, (p.Bits()+7)/8)
		mask := maskBytes(p.Bits())[:n]
		m := []expr.Any{&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: offset, Len: uint32(n)}}
		if p.Bits() != 8*n {
			m = append(m, &expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: uint32(n), Mask: mask, Xor: make([]byte, n)})
		}
		return append(m, &expr.Cmp{Op: op, Register: 1, Data: and(p.Addr().AsSlice()[:n], mask)})
	}
	var saddr, daddr uint32 = 8, 24 // offsets in the IPv6 header
	if r.IPv4() {
		saddr, daddr = 12, 16
	}
	if r.Saddr.IsValid() {
		e = append(e, match(saddr, r.Saddr, expr.CmpOpEq)...)
	}
	if r.Daddr.IsValid() {
		e = append(e, match(daddr, r.Daddr, expr.CmpOpEq)...)
	}
	for _, p := range r.SaddrNot {
		e = append(e, match(saddr, p, expr.CmpOpNeq)...)
	}
	if r.UDPDport != 0 {
		e = append(e,
			&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.IPPROTO_UDP}},
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 2, Len: 2},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binary.BigEndian.AppendUint16(nil, r.UDPDport)},
		)
	}
	if r.IifPrefix != "" {
		e = append(e,
			&expr.Meta{Key: expr.MetaKeyIIFNAME, Register: 1},
			// comparing only the prefix's bytes matches "prefix*"
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte(r.IifPrefix)},
		)
	}
	for _, n := range r.ExceptIif {
		name := make([]byte, 16) // IFNAMSIZ, NUL-padded: an exact match
		copy(name, n)
		e = append(e,
			&expr.Meta{Key: expr.MetaKeyIIFNAME, Register: 1},
			&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: name},
		)
	}
	return append(e, &expr.Counter{}, &expr.Verdict{Kind: expr.VerdictDrop})
}

func maskBytes(bits int) []byte {
	m := make([]byte, 16)
	for i := 0; i < bits; i++ {
		m[i/8] |= 0x80 >> (i % 8)
	}
	return m
}

func and(a, b []byte) []byte {
	out := bytes.Clone(a)
	for i := range out {
		out[i] &= b[i]
	}
	return out
}
