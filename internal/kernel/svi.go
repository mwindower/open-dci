package kernel

import (
	"fmt"

	"github.com/vishvananda/netlink"
)

// VNIPath is the device chain that carries one EVPN L3VNI of the base config, in
// one of two layouts:
//   - a VLAN-aware bridge (as e.g. metal-networker sets it up): VRF <- SVI
//     (vlan device on the bridge) <- bridge <- vxlan port with the SVI's VLAN
//     as PVID
//   - a plain bridge per VNI: VRF <- bridge <- vxlan port. zebra-rs only
//     handles this one.
type VNIPath struct {
	VRF    string
	SVI    netlink.Link // nil with a plain bridge
	Bridge netlink.Link
	Vxlan  netlink.Link
}

// Links returns the devices whose MTU limits routed traffic of the VNI,
// in the order they must be raised (bridge before its upper SVI).
func (p VNIPath) Links() []netlink.Link {
	if p.SVI == nil {
		return []netlink.Link{p.Bridge, p.Vxlan}
	}
	return []netlink.Link{p.Bridge, p.Vxlan, p.SVI}
}

// FindVNIPath discovers the device chain of the L3VNI bound to vrf. It
// derives everything from the kernel state instead of relying on names.
func FindVNIPath(vrf string) (*VNIPath, error) {
	v, err := netlink.LinkByName(vrf)
	if err != nil {
		return nil, fmt.Errorf("vrf %s: %w", vrf, err)
	}
	links, err := netlink.LinkList()
	if err != nil {
		return nil, err
	}
	p := &VNIPath{VRF: vrf}
	var vid int
	for _, l := range links {
		vl, ok := l.(*netlink.Vlan)
		if !ok || l.Attrs().MasterIndex != v.Attrs().Index {
			continue
		}
		parent, err := netlink.LinkByIndex(l.Attrs().ParentIndex)
		if err != nil || parent.Type() != "bridge" {
			continue
		}
		p.SVI, p.Bridge, vid = l, parent, vl.VlanId
		break
	}
	if p.SVI == nil {
		return plainVNIPath(p, v.Attrs().Index, links)
	}
	vlans, err := netlink.BridgeVlanList()
	if err != nil {
		return nil, err
	}
	for _, l := range links {
		if l.Type() != "vxlan" || l.Attrs().MasterIndex != p.Bridge.Attrs().Index {
			continue
		}
		for _, info := range vlans[int32(l.Attrs().Index)] {
			if int(info.Vid) == vid && info.PortVID() {
				p.Vxlan = l
			}
		}
	}
	if p.Vxlan == nil {
		return nil, fmt.Errorf("vrf %s: no vxlan port with PVID %d on %s", vrf, vid, p.Bridge.Attrs().Name)
	}
	return p, nil
}

// plainVNIPath looks for a bridge in the VRF with a vxlan port.
func plainVNIPath(p *VNIPath, vrf int, links []netlink.Link) (*VNIPath, error) {
	for _, br := range links {
		if br.Type() != "bridge" || br.Attrs().MasterIndex != vrf {
			continue
		}
		for _, l := range links {
			if l.Type() == "vxlan" && l.Attrs().MasterIndex == br.Attrs().Index {
				p.Bridge, p.Vxlan = br, l
				return p, nil
			}
		}
	}
	return nil, fmt.Errorf("vrf %s: neither an SVI (vlan device on a bridge) nor a bridge with a vxlan port found", p.VRF)
}

// MinMTU returns the smallest MTU along the path.
func (p VNIPath) MinMTU() int {
	m := 0
	for _, l := range p.Links() {
		if m == 0 || l.Attrs().MTU < m {
			m = l.Attrs().MTU
		}
	}
	return m
}

// RaiseMTU raises every device of the path to at least mtu (it never lowers).
func (p VNIPath) RaiseMTU(mtu int) error {
	for _, l := range p.Links() {
		if l.Attrs().MTU >= mtu {
			continue
		}
		if err := SetMTU(l, mtu); err != nil {
			return err
		}
	}
	return nil
}
