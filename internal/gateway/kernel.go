package gateway

import (
	"fmt"
	"net"
	"net/netip"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/mwindower/open-dci/internal/config"
	"github.com/mwindower/open-dci/internal/kernel"
	"github.com/mwindower/open-dci/internal/zebra"
)

var sysctls = []struct{ key, value string }{
	{"net.ipv4.ip_forward", "1"},
	{"net.ipv6.conf.all.forwarding", "1"},
	{"net.ipv6.conf.all.seg6_enabled", "1"},
	{"net.ipv6.conf.default.seg6_enabled", "1"},
	// outer flow label from the inner flow: without it, all SRv6 traffic
	// between two gateways (same loopback, same SID, flow label 0 for IPv4
	// tenants) takes a single path through every ECMP group on the way
	{"net.ipv6.seg6_flowlabel", "1"},
	// required for End.DT4/DT46; only exists once a VRF exists (checked before)
	{"net.vrf.strict_mode", "1"},
}

// preflightKernel verifies that the transport VRF (if any) exists. It belongs
// to the gateway's base config; open-dci only creates the tenant VRFs.
func preflightKernel(cfg *config.Config) error {
	if !cfg.Transport.InVRF() {
		return nil
	}
	ok, err := kernel.IsVRF(cfg.Transport.VRF)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("transport vrf %s does not exist (it belongs to the base config)", cfg.Transport.VRF)
	}
	return nil
}

// EnsureKernel applies the kernel part of the gateway. It is idempotent.
//
//   - provisioned L3VNIs: VRF, bridge and VXLAN device per network; in their
//     tables "unreachable default" (no fall-through to main) and "throw
//     <locatorBlock>" (the outer lookup of SRv6 encapsulation needs main)
//   - the ingress filter at the gateway's edge of the SRv6 domain (FilterRules)
//   - sysctls: forwarding, seg6_enabled, net.vrf.strict_mode
//   - the gateway loopback (<locator>::1) on lo, and as the source of the SRv6
//     encapsulation (zebra-rs leaves that to the kernel's source selection)
//
// With the transport in a VRF (DCI network) additionally:
//
//   - the veth pair joining the default VRF and the transport VRF, with fixed
//     link-local addresses, and the routes across it: the locator block from
//     the default VRF, the own locator and loopback from the transport VRF
//   - MTU of the transport VRF's device chain raised to cfg.Transport.MTU
//     (a base config with 9000 black-holes full-size SRv6 packets)
//   - the "lookup local" ip rule moved behind the l3mdev rule, so traffic to
//     the loopback that arrives in the transport VRF crosses the veth instead
//     of being answered inside the VRF
func EnsureKernel(cfg *config.Config, id zebra.Identity) error {
	if err := preflightKernel(cfg); err != nil {
		return err
	}
	block := netip.MustParsePrefix(cfg.Gateway.LocatorBlock)
	for _, v := range l3vnis(cfg, id) {
		if err := kernel.EnsureL3VNI(v); err != nil {
			return fmt.Errorf("vrf %s: %w", v.VRF, err)
		}
		if err := kernel.EnsureThrow(v.Table, block); err != nil {
			return fmt.Errorf("vrf %s: %w", v.VRF, err)
		}
	}
	if err := ensureFilter(cfg); err != nil {
		return err
	}
	for _, s := range sysctls {
		if err := kernel.Sysctl(s.key, s.value); err != nil {
			return err
		}
	}
	lo, err := netlink.LinkByName("lo")
	if err != nil {
		return err
	}
	if err := kernel.EnsureAddrs(lo, cfg.Gateway.Loopback().String()+"/128"); err != nil {
		return err
	}
	if err := kernel.EnsureTunnelSource(cfg.Gateway.Loopback()); err != nil {
		return err
	}
	if !cfg.Transport.InVRF() {
		return nil
	}
	path, err := kernel.FindVNIPath(cfg.Transport.VRF)
	if err != nil {
		return fmt.Errorf("transport vrf: %w", err)
	}
	if err := path.RaiseMTU(cfg.Transport.MTU); err != nil {
		return fmt.Errorf("transport vrf: %w", err)
	}
	if err := kernel.EnsureVeth(kernel.Veth{
		Name:               cfg.Transport.Veth,
		Addresses:          []string{zebra.VethLL + "/64"},
		Peer:               cfg.Transport.VethPeer,
		PeerVRF:            cfg.Transport.VRF,
		PeerAddresses:      []string{zebra.VethPeerLL + "/64"},
		MTU:                cfg.Transport.MTU,
		NoLinkLocalAutoGen: true,
	}); err != nil {
		return err
	}
	routes, err := vethRoutes(cfg)
	if err != nil {
		return err
	}
	if err := kernel.EnsureVethRoutes(routes); err != nil {
		return err
	}
	// again: a veth created just now has an index to skip
	if err := ensureFilter(cfg); err != nil {
		return err
	}
	return kernel.MoveLocalRule()
}

// vethRoutes are the routes between the default VRF and the transport VRF.
func vethRoutes(cfg *config.Config) ([]kernel.VethRoute, error) {
	l, err := netlink.LinkByName(cfg.Transport.VRF)
	if err != nil {
		return nil, err
	}
	vrf, ok := l.(*netlink.Vrf)
	if !ok {
		return nil, fmt.Errorf("%s is not a vrf", cfg.Transport.VRF)
	}
	in := kernel.VethRoute{Dst: netip.MustParsePrefix(cfg.Gateway.Locator), Via: netip.MustParseAddr(zebra.VethLL), Dev: cfg.Transport.VethPeer, Table: int(vrf.Table)}
	out := []kernel.VethRoute{
		{Dst: netip.MustParsePrefix(cfg.Gateway.LocatorBlock), Via: netip.MustParseAddr(zebra.VethPeerLL), Dev: cfg.Transport.Veth, Table: unix.RT_TABLE_MAIN},
		in,
	}
	if cfg.Gateway.Anycast() {
		in.Dst = netip.PrefixFrom(cfg.Gateway.Loopback(), 128)
		out = append(out, in)
	}
	return out, nil
}

// ensureFilter installs the ingress filter. In DCI network mode every packet
// passes prerouting several times, and two of these passes can't find anything:
//
//   - on the transport VRF's device: the same packet was checked right before on
//     the interface it arrived on (a packet entering a VRF passes twice)
//   - on the veth's DCI-VRF end: it only carries what the default VRF sends. The
//     own-source rules exempt it anyway, and a packet to the own locator or
//     loopback has to come back through the veth's other end, which is checked.
func ensureFilter(cfg *config.Config) error {
	var skip []string
	if cfg.Transport.InVRF() {
		skip = []string{cfg.Transport.VethPeer, cfg.Transport.VRF}
	}
	return kernel.EnsureFilter(FilterTable, FilterRules(cfg), skip...)
}

// FilterTable is the nftables table (ip6, and ip for VXLAN) of the gateway's
// ingress filter.
const FilterTable = "open-dci"

// FilterRules is the gateway's part of filtering at the edge of the SRv6
// domain. Tenants must never reach the transport (the other tenants' SIDs
// would decapsulate their packets into foreign VRFs), and the own SIDs and
// loopback only accept packets from inside the locator block. Exempt, since
// they can't come from outside the domain: the gateway's own packets (via lo),
// and link-local sources, which only the attached link can send (the own DCI
// VRF via the veth, or the exit), e.g. ICMPv6 errors to the encap source.
// Packets that claim the gateway's own locator or loopback as source but
// arrive from outside are forged: they are inside the block, so only these
// rules catch them. Exempt from them is also the veth's DCI-VRF end, where
// the gateway's own encapsulated packets enter the transport VRF, and the
// transport VRF itself: a packet entering a VRF passes prerouting a second
// time with the VRF device as input interface. Forged packets from the DCI
// network come back through the default VRF's end of the veth. With
// gateway.vxlanSources, VXLAN only comes from the fabric's VTEPs.
func FilterRules(cfg *config.Config) []kernel.DropRule {
	block := netip.MustParsePrefix(cfg.Gateway.LocatorBlock)
	locator := netip.MustParsePrefix(cfg.Gateway.Locator)
	ll := netip.MustParsePrefix("fe80::/10")
	local := []string{"lo"}
	own := local
	if cfg.Transport.InVRF() {
		own = []string{"lo", cfg.Transport.VethPeer, cfg.Transport.VRF}
	}
	rules := []kernel.DropRule{
		{Name: "tenant-to-transport", IifPrefix: kernel.L3VNIBridgePrefix, Daddr: block},
		{Name: "locator-from-outside", ExceptIif: local, Daddr: locator, SaddrNot: []netip.Prefix{block, ll}},
		{Name: "own-locator-spoofed", ExceptIif: own, Saddr: locator},
	}
	if cfg.Gateway.Anycast() {
		lo := netip.PrefixFrom(cfg.Gateway.Loopback(), 128)
		rules = append(rules,
			kernel.DropRule{Name: "loopback-from-outside", ExceptIif: local, Daddr: lo, SaddrNot: []netip.Prefix{block, ll}},
			kernel.DropRule{Name: "own-loopback-spoofed", ExceptIif: own, Saddr: lo},
		)
	}
	if len(cfg.Gateway.VXLANSources) > 0 {
		r := kernel.DropRule{Name: "vxlan-from-outside", ExceptIif: local, UDPDport: kernel.VXLANPort}
		for _, s := range cfg.Gateway.VXLANSources {
			r.SaddrNot = append(r.SaddrNot, netip.MustParsePrefix(s))
		}
		rules = append(rules, r)
	}
	return rules
}

// l3vnis returns the L3VNIs open-dci provisions. The VTEP defaults to the
// BGP router-id.
func l3vnis(cfg *config.Config, id zebra.Identity) []kernel.L3VNI {
	vtep := cfg.Gateway.VTEP
	if vtep == "" {
		vtep = id.RouterID
	}
	mac, _ := net.ParseMAC(zebra.RouterMAC(id.RouterID))
	var out []kernel.L3VNI
	for _, n := range cfg.Networks {
		out = append(out, kernel.L3VNI{
			VRF: n.VRF, Table: n.Table, VNI: n.VNI,
			Bridge: n.BridgeName(), Vxlan: n.VxlanName(),
			VTEP: net.ParseIP(vtep), MTU: cfg.Transport.TenantMTU, MAC: mac,
		})
	}
	return out
}

// removeStaleL3VNIs deletes provisioned devices that are no longer
// configured and returns the deleted VRFs.
func removeStaleL3VNIs(cfg *config.Config, id zebra.Identity) ([]string, error) {
	keep := map[string]bool{}
	for _, v := range l3vnis(cfg, id) {
		keep[v.VRF], keep[v.Bridge], keep[v.Vxlan] = true, true, true
	}
	return kernel.RemoveL3VNIs(keep)
}
