package kernel

import (
	"fmt"
	"net/netip"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// Generic netlink family "SEG6" (linux/seg6_genl.h).
const (
	seg6Family       = "SEG6"
	seg6Version      = 1
	seg6CmdSetTunsrc = 3
	seg6CmdGetTunsrc = 4
	seg6AttrDst      = 1
)

// EnsureTunnelSource sets the source address of the network namespace's SRv6
// encapsulation ("ip sr tunsrc set"). FRR does this itself (encapsulation
// source-address); zebra-rs doesn't, and the kernel would otherwise pick an
// address of the outgoing interface, which the remote gateways' ingress
// filters drop.
func EnsureTunnelSource(a netip.Addr) error {
	if got, err := TunnelSource(); err == nil && got == a {
		return nil
	}
	b := a.As16()
	if _, err := seg6Request(seg6CmdSetTunsrc, unix.NLM_F_ACK, nl.NewRtAttr(seg6AttrDst, b[:])); err != nil {
		return fmt.Errorf("srv6 encapsulation source %s: %w", a, err)
	}
	return nil
}

// TunnelSource returns the source address of the SRv6 encapsulation, "::" if
// the kernel chooses it per packet.
func TunnelSource() (netip.Addr, error) {
	msgs, err := seg6Request(seg6CmdGetTunsrc, 0)
	if err != nil {
		return netip.Addr{}, err
	}
	for _, m := range msgs {
		if len(m) < nl.SizeofGenlmsg {
			continue
		}
		attrs, err := nl.ParseRouteAttr(m[nl.SizeofGenlmsg:])
		if err != nil {
			return netip.Addr{}, err
		}
		for _, at := range attrs {
			if a, ok := netip.AddrFromSlice(at.Value); ok && at.Attr.Type == seg6AttrDst {
				return a, nil
			}
		}
	}
	return netip.Addr{}, fmt.Errorf("the kernel returned no SRv6 encapsulation source")
}

func seg6Request(cmd uint8, flags int, attrs ...*nl.RtAttr) ([][]byte, error) {
	fam, err := netlink.GenlFamilyGet(seg6Family)
	if err != nil {
		return nil, fmt.Errorf("generic netlink family %s: %w", seg6Family, err)
	}
	req := nl.NewNetlinkRequest(int(fam.ID), flags)
	req.AddData(&nl.Genlmsg{Command: cmd, Version: seg6Version})
	for _, a := range attrs {
		req.AddData(a)
	}
	return req.Execute(unix.NETLINK_GENERIC, 0)
}
