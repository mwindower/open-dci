// Package bmp is the lab's BMP station (RFC 7854, Loc-RIB: RFC 9069): it
// keeps the routes each gateway's FRR reports, for the e2e tests. It decodes
// only what they need: the prefixes of IPv4/IPv6 unicast and VPN and EVPN
// type-5 routes, not their attributes.
package bmp

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/netip"
)

// BMP message types.
const (
	typeRouteMonitoring = 0
	typePeerDown        = 2
	typePeerUp          = 3
	typeInitiation      = 4
)

const (
	headerLen  = 6
	perPeerLen = 42
	maxMessage = 1 << 20 // FRR's are far smaller; bounds a broken length
	peerLocRIB = 3
	flagIPv6   = 0x80
	flagPost   = 0x40
	sysNameTLV = 2
)

var errShort = errors.New("message too short")

// readMessage reads one BMP message: its type and its body.
func readMessage(r io.Reader) (typ byte, body []byte, err error) {
	var h [headerLen]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(h[1:5])
	if h[0] != 3 || n < headerLen || n > maxMessage {
		return 0, nil, fmt.Errorf("bad BMP header: version %d, length %d", h[0], n)
	}
	body = make([]byte, n-headerLen)
	_, err = io.ReadFull(r, body)
	return h[5], body, err
}

// peerHeader is the per-peer header.
type peerHeader struct {
	rib  string // pre-policy, post-policy or loc-rib
	addr netip.Addr
	asn  uint32
}

func parsePeer(b []byte) (p peerHeader, rest []byte, err error) {
	if len(b) < perPeerLen {
		return p, nil, errShort
	}
	switch {
	case b[0] == peerLocRIB:
		p.rib = "loc-rib"
	case b[1]&flagPost != 0:
		p.rib = "post-policy"
	default:
		p.rib = "pre-policy"
	}
	if b[1]&flagIPv6 != 0 || b[0] == peerLocRIB {
		p.addr = netip.AddrFrom16([16]byte(b[10:26]))
	} else {
		p.addr = netip.AddrFrom4([4]byte(b[22:26]))
	}
	p.asn = binary.BigEndian.Uint32(b[26:30])
	return p, b[perPeerLen:], nil
}

// sysName returns the router's name from an initiation message.
func sysName(b []byte) string {
	for len(b) >= 4 {
		t, n := binary.BigEndian.Uint16(b), int(binary.BigEndian.Uint16(b[2:]))
		if len(b) < 4+n {
			break
		}
		if t == sysNameTLV {
			return string(b[4 : 4+n])
		}
		b = b[4+n:]
	}
	return ""
}

// change is what an UPDATE does to one family's routes.
type change struct {
	family    string
	announced bool
	routes    []string
}

// parseUpdate decodes a BGP UPDATE (with its header).
func parseUpdate(b []byte) ([]change, error) {
	if len(b) < 23 || b[18] != 2 {
		return nil, errors.New("not a BGP UPDATE")
	}
	b = b[19:]
	withdrawn, b, err := lenPrefixed(b)
	if err != nil {
		return nil, err
	}
	attrs, nlri, err := lenPrefixed(b)
	if err != nil {
		return nil, err
	}
	var out []change
	add := func(afi uint16, safi byte, announced bool, nlri []byte) error {
		family, routes, err := parseNLRI(afi, safi, nlri)
		if err == nil && len(routes) > 0 {
			out = append(out, change{family, announced, routes})
		}
		return err
	}
	if err := add(1, 1, false, withdrawn); err != nil {
		return nil, err
	}
	if err := add(1, 1, true, nlri); err != nil {
		return nil, err
	}
	for len(attrs) > 0 {
		if len(attrs) < 3 {
			return nil, errShort
		}
		flags, typ, n, off := attrs[0], attrs[1], int(attrs[2]), 3
		if flags&0x10 != 0 { // extended length
			if len(attrs) < 4 {
				return nil, errShort
			}
			n, off = int(binary.BigEndian.Uint16(attrs[2:])), 4
		}
		if len(attrs) < off+n {
			return nil, errShort
		}
		v := attrs[off : off+n]
		attrs = attrs[off+n:]
		if (typ != 14 && typ != 15) || len(v) < 3 {
			continue
		}
		afi, safi, v := binary.BigEndian.Uint16(v), v[2], v[3:]
		if typ == 14 { // MP_REACH_NLRI: next hop, reserved byte
			if len(v) < 1 || len(v) < 2+int(v[0]) {
				return nil, errShort
			}
			v = v[2+int(v[0]):]
		}
		if err := add(afi, safi, typ == 14, v); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func lenPrefixed(b []byte) (v, rest []byte, err error) {
	if len(b) < 2 {
		return nil, nil, errShort
	}
	n := int(binary.BigEndian.Uint16(b))
	if len(b) < 2+n {
		return nil, nil, errShort
	}
	return b[2 : 2+n], b[2+n:], nil
}

// parseNLRI returns the routes of an NLRI field: "PREFIX", or "RD PREFIX"
// for the VPN families and EVPN type-5. Other families and EVPN route types
// are ignored.
func parseNLRI(afi uint16, safi byte, b []byte) (family string, routes []string, err error) {
	if afi == 25 && safi == 70 {
		routes, err = parseEVPN(b)
		return "evpn", routes, err
	}
	if (afi != 1 && afi != 2) || (safi != 1 && safi != 128) {
		return "", nil, nil
	}
	family, skip := fmt.Sprintf("ipv%d-unicast", 2*afi+2), 0
	if safi == 128 {
		family, skip = fmt.Sprintf("ipv%d-vpn", 2*afi+2), 11 // one label, RD
	}
	for len(b) > 0 {
		bits := int(b[0]) - 8*skip
		if bits < 0 {
			return "", nil, fmt.Errorf("%s: bad prefix length %d", family, b[0])
		}
		n := (bits + 7) / 8
		if len(b) < 1+skip+n {
			return "", nil, errShort
		}
		p, err := prefix(afi == 2, b[1+skip:1+skip+n], bits)
		if err != nil {
			return "", nil, err
		}
		if skip > 0 {
			p = rd(b[4:12]) + " " + p
		}
		routes = append(routes, p)
		b = b[1+skip+n:]
	}
	return family, routes, nil
}

// parseEVPN returns the type-5 routes (RFC 9136): RD, ESI (10 bytes),
// Ethernet tag (4), prefix length, prefix, gateway, label.
func parseEVPN(b []byte) (routes []string, err error) {
	for len(b) > 0 {
		if len(b) < 2 || len(b) < 2+int(b[1]) {
			return nil, errShort
		}
		typ, v := b[0], b[2:2+int(b[1])]
		b = b[2+len(v):]
		if typ != 5 {
			continue
		}
		size := map[int]int{34: 4, 58: 16}[len(v)]
		if size == 0 {
			return nil, fmt.Errorf("EVPN type-5 route of %d bytes", len(v))
		}
		p, err := prefix(size == 16, v[23:23+size], int(v[22]))
		if err != nil {
			return nil, err
		}
		routes = append(routes, rd(v[:8])+" "+p)
	}
	return routes, nil
}

func prefix(v6 bool, b []byte, bits int) (string, error) {
	var a16 [16]byte
	var addr netip.Addr
	if v6 {
		if len(b) > 16 {
			return "", errShort
		}
		copy(a16[:], b)
		addr = netip.AddrFrom16(a16)
	} else {
		if len(b) > 4 {
			return "", fmt.Errorf("IPv4 prefix of %d bytes", len(b))
		}
		copy(a16[:4], b)
		addr = netip.AddrFrom4([4]byte(a16[:4]))
	}
	p, err := addr.Prefix(bits)
	return p.String(), err
}

func rd(b []byte) string {
	switch binary.BigEndian.Uint16(b) {
	case 1:
		return fmt.Sprintf("%s:%d", netip.AddrFrom4([4]byte(b[2:6])), binary.BigEndian.Uint16(b[6:]))
	case 2:
		return fmt.Sprintf("%d:%d", binary.BigEndian.Uint32(b[2:]), binary.BigEndian.Uint16(b[6:]))
	}
	return fmt.Sprintf("%d:%d", binary.BigEndian.Uint16(b[2:]), binary.BigEndian.Uint32(b[4:]))
}
