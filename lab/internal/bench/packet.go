package bench

import (
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
)

// Direction of the traffic through the gateway.
type Direction string

const (
	Encap Direction = "encap" // fabric → remote partition: VXLAN in, SRv6 out
	Decap Direction = "decap" // remote partition → fabric: SRv6 in, VXLAN out
	Both  Direction = "both"  // half of each
)

// ParseDirection validates a direction's name.
func ParseDirection(s string) (Direction, error) {
	switch d := Direction(s); d {
	case Encap, Decap, Both:
		return d, nil
	}
	return "", fmt.Errorf("direction %q: want %s, %s or %s", s, Encap, Decap, Both)
}

const (
	etherIPv4, etherIPv6 = 0x0800, 0x86dd
	protoUDP             = 17
	protoIPIP            = 4
	protoRouting         = 43
	portVXLAN            = 4789

	ethLen, ipv4Len, ipv6Len, udpLen, vxlanLen = 14, 20, 40, 8, 8
	srhLen                                     = 24 // SRH with one segment

	// MinSize is the smallest tenant packet (IPv4 + UDP header).
	MinSize = ipv4Len + udpLen
)

// Traffic describes one kind of generated traffic.
type Traffic struct {
	Dir       Direction `json:"dir"`
	Size      int       `json:"size"`    // tenant IPv4 packet, bytes
	Tenants   int       `json:"tenants"` // the first n of the DUT's
	Flows     int       `json:"flows"`   // per tenant and direction
	FlowLabel bool      `json:"flowLabel"`
}

// flow is a tenant flow: its addresses and ports, and the entropy an
// encapsulating router derives from them.
type flow struct {
	src, dst     netip.Addr
	sport, dport uint16
	hash         uint32
}

func makeFlow(i int, d Direction) flow {
	host := func(net byte) netip.Addr { return netip.AddrFrom4([4]byte{10, net, byte(i >> 8), byte(i)}) }
	f := flow{src: host(1), dst: host(2), sport: uint16(1024 + i%50000), dport: 5001}
	if d == Decap {
		f.src, f.dst = f.dst, f.src
	}
	// any well-mixed hash does; it only has to differ per flow
	h := uint32(i+1) * 2654435761
	f.hash = h ^ h>>15
	return f
}

// Frames builds the Ethernet frames of the traffic: every tenant's flows once.
func Frames(t Traffic, info *Info, src net.HardwareAddr) ([][]byte, error) {
	switch {
	case t.Tenants < 1 || t.Tenants > len(info.RMACs):
		return nil, fmt.Errorf("tenants: %d, the DUT has %d", t.Tenants, len(info.RMACs))
	case t.Flows < 1 || t.Flows > 1<<16:
		return nil, fmt.Errorf("flows: %d, want 1 to 65536", t.Flows)
	case t.Size < MinSize || t.Size > 9000:
		return nil, fmt.Errorf("size: %d, want %d to 9000", t.Size, MinSize)
	}
	dst, err := net.ParseMAC(info.MAC)
	if err != nil {
		return nil, err
	}
	dirs := []Direction{t.Dir}
	if t.Dir == Both {
		dirs = []Direction{Encap, Decap}
	}
	var out [][]byte
	// neighbouring frames belong to different tenants and directions
	for i := range t.Flows {
		for n := range t.Tenants {
			for _, d := range dirs {
				f := makeFlow(i, d)
				inner := tenantPacket(f, t.Size)
				var p []byte
				if d == Encap {
					rmac, err := net.ParseMAC(info.RMACs[n])
					if err != nil {
						return nil, err
					}
					p = vxlan(leafVTEP, tenantVNI(n), f.hash, ether(rmac, leafMAC[:], etherIPv4, inner))
				} else {
					label := f.hash
					if !t.FlowLabel {
						label = 0
					}
					p = srv6(netip.MustParseAddr(remoteGateway), sid(localLocator, n), label, inner)
					if info.Mode != ModeDCI {
						out = append(out, ether(dst, src, etherIPv6, p))
						continue
					}
					rmac, err := net.ParseMAC(info.DCIRMAC)
					if err != nil {
						return nil, err
					}
					p = vxlan(exitVTEP, dciVNI, label, ether(rmac, exitMAC[:], etherIPv6, p))
				}
				out = append(out, ether(dst, src, etherIPv4, p))
			}
		}
	}
	return out, nil
}

func ether(dst, src net.HardwareAddr, typ uint16, payload []byte) []byte {
	b := make([]byte, 0, ethLen+len(payload))
	b = append(append(b, dst...), src...)
	b = binary.BigEndian.AppendUint16(b, typ)
	return append(b, payload...)
}

func ipv4(src, dst netip.Addr, payload []byte) []byte {
	b := make([]byte, ipv4Len, ipv4Len+len(payload))
	b[0], b[8], b[9] = 0x45, 64, protoUDP
	binary.BigEndian.PutUint16(b[2:], uint16(ipv4Len+len(payload)))
	copy(b[12:], src.AsSlice())
	copy(b[16:], dst.AsSlice())
	var sum uint32
	for i := 0; i < ipv4Len; i += 2 {
		sum += uint32(binary.BigEndian.Uint16(b[i:]))
	}
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	binary.BigEndian.PutUint16(b[10:], ^uint16(sum))
	return append(b, payload...)
}

// udp without checksum (allowed for IPv4, and what VXLAN uses there)
func udp(sport, dport uint16, payload []byte) []byte {
	b := binary.BigEndian.AppendUint16(nil, sport)
	b = binary.BigEndian.AppendUint16(b, dport)
	b = binary.BigEndian.AppendUint16(b, uint16(udpLen+len(payload)))
	return append(append(b, 0, 0), payload...)
}

func tenantPacket(f flow, size int) []byte {
	return ipv4(f.src, f.dst, udp(f.sport, f.dport, make([]byte, size-MinSize)))
}

// vxlan wraps a frame like a fabric's VTEP: the UDP source port carries the entropy.
func vxlan(from string, vni, hash uint32, frame []byte) []byte {
	b := []byte{0x08, 0, 0, 0, byte(vni >> 16), byte(vni >> 8), byte(vni), 0}
	return ipv4(netip.MustParseAddr(from), netip.MustParseAddr(dutVTEP),
		udp(uint16(49152+hash%16384), portVXLAN, append(b, frame...)))
}

// srv6 wraps a tenant packet like the kernel's "encap seg6 mode encap" with
// one segment: IPv6, SRH, packet.
func srv6(src, sid netip.Addr, label uint32, inner []byte) []byte {
	b := make([]byte, ipv6Len, ipv6Len+srhLen+len(inner))
	binary.BigEndian.PutUint32(b, 6<<28|label&0xfffff)
	binary.BigEndian.PutUint16(b[4:], uint16(srhLen+len(inner)))
	b[6], b[7] = protoRouting, 64
	copy(b[8:], src.AsSlice())
	copy(b[24:], sid.AsSlice())
	// next header, length in 8 bytes - 1, type 4 (SRH), segments left, last entry, flags, tag
	b = append(b, protoIPIP, srhLen/8-1, 4, 0, 0, 0, 0, 0)
	b = append(b, sid.AsSlice()...)
	return append(b, inner...)
}

// Parsed is a frame taken apart down to the tenant packet.
type Parsed struct {
	VNIs      []uint32   // of the VXLAN headers, outermost first
	SRv6Dst   netip.Addr // destination SID, if any
	SRv6Src   netip.Addr
	FlowLabel uint32
	SRv6Bytes int // IPv6 header and extension headers
	Src, Dst  netip.Addr
	Sport     uint16
	Size      int
}

// Parse decodes any nesting of Ethernet, VXLAN, SRv6 around an IPv4/UDP packet.
func Parse(b []byte) (*Parsed, error) {
	p := &Parsed{}
	if len(b) < ethLen {
		return nil, fmt.Errorf("short frame")
	}
	typ := binary.BigEndian.Uint16(b[12:])
	b = b[ethLen:]
	for {
		switch typ {
		case etherIPv6:
			if len(b) < ipv6Len {
				return nil, fmt.Errorf("short IPv6 packet")
			}
			p.FlowLabel = binary.BigEndian.Uint32(b) & 0xfffff
			p.SRv6Src, _ = netip.AddrFromSlice(b[8:24])
			p.SRv6Dst, _ = netip.AddrFromSlice(b[24:40])
			next, n := b[6], ipv6Len
			if next == protoRouting {
				if len(b) < n+8 {
					return nil, fmt.Errorf("short routing header")
				}
				next, n = b[n], n+(int(b[n+1])+1)*8
			}
			if next != protoIPIP || len(b) < n {
				return nil, fmt.Errorf("IPv6 next header %d, want IPv4", next)
			}
			p.SRv6Bytes = n
			typ, b = etherIPv4, b[n:]
		case etherIPv4:
			if len(b) < MinSize || b[0] != 0x45 || b[9] != protoUDP {
				return nil, fmt.Errorf("not an IPv4/UDP packet")
			}
			if binary.BigEndian.Uint16(b[ipv4Len+2:]) == portVXLAN {
				if len(b) < MinSize+vxlanLen+ethLen {
					return nil, fmt.Errorf("short VXLAN packet")
				}
				b = b[MinSize:]
				p.VNIs = append(p.VNIs, binary.BigEndian.Uint32(b[4:])>>8)
				b = b[vxlanLen:]
				typ = binary.BigEndian.Uint16(b[12:])
				b = b[ethLen:]
				continue
			}
			p.Src, _ = netip.AddrFromSlice(b[12:16])
			p.Dst, _ = netip.AddrFromSlice(b[16:20])
			p.Sport = binary.BigEndian.Uint16(b[ipv4Len:])
			p.Size = int(binary.BigEndian.Uint16(b[2:]))
			return p, nil
		default:
			return nil, fmt.Errorf("ethertype %#04x", typ)
		}
	}
}

// Forwarded checks that out is in, forwarded by the gateway: the same tenant
// packet in the other encapsulation. (The kernel's SRv6 encapsulation doesn't
// decrement the tenant packet's TTL, so that doesn't tell.)
func Forwarded(in, out *Parsed, mode Mode) error {
	if out.Src != in.Src || out.Dst != in.Dst || out.Sport != in.Sport || out.Size != in.Size {
		return fmt.Errorf("another tenant packet: %+v", out)
	}
	// from the fabric: VXLAN with the tenant's VNI, no SRv6
	tenant := func(p *Parsed) uint32 {
		if p.SRv6Dst.IsValid() {
			a := p.SRv6Dst.As16()
			return uint32(a[6])<<8 | uint32(a[7])
		}
		return p.VNIs[len(p.VNIs)-1]
	}
	if !out.SRv6Dst.IsValid() && len(out.VNIs) == 0 {
		return fmt.Errorf("not encapsulated")
	}
	if tenant(in) != tenant(out) {
		return fmt.Errorf("tenant %d came out as %d", tenant(in), tenant(out))
	}
	if in.SRv6Dst.IsValid() {
		if out.SRv6Dst.IsValid() {
			return fmt.Errorf("still SRv6")
		}
		return nil
	}
	switch {
	case !out.SRv6Dst.IsValid():
		return fmt.Errorf("no SRv6 encapsulation")
	case !netip.MustParsePrefix(remoteLocator).Contains(out.SRv6Dst):
		return fmt.Errorf("SID %s is not the remote gateway's", out.SRv6Dst)
	case out.SRv6Src != netip.MustParseAddr(localLoopback):
		return fmt.Errorf("SRv6 source %s, want %s", out.SRv6Src, localLoopback)
	case mode == ModeDCI && (len(out.VNIs) != 1 || out.VNIs[0] != dciVNI):
		return fmt.Errorf("not in the DCI network: VNIs %v", out.VNIs)
	}
	return nil
}
