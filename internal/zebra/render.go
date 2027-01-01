// Package zebra renders the configuration open-dci adds to zebra-rs, compares
// it with the running one, and talks to the daemon through vtyctl.
//
// Everything is handled in the "formal" form of zebra-rs's running
// configuration: one "set <path> [value]" line per leaf. The configuration
// open-dci adds is a set of such lines, drift is a set difference, and changes
// are applied as one atomic commit of "delete" and "set" lines.
package zebra

import (
	"fmt"
	"net/netip"
	"slices"

	"github.com/mwindower/open-dci/internal/config"
)

// Link-local addresses of the veth pair between the default VRF (VethLL) and
// the transport VRF (VethPeerLL). They are fixed because the veth is point-to-point
// and never leaves the box; link-local keeps them out of any redistribution.
const (
	VethLL     = "fe80::1"
	VethPeerLL = "fe80::2"
)

// Identity is what open-dci needs to know about the existing setup. It is
// taken from the config or discovered from zebra-rs.
type Identity struct {
	ASN      uint32
	RouterID string
	// Withhold leaves out the announcement of locator and loopback while the
	// gateway can't deliver traffic yet: a locator announced before the tenant
	// VRFs hold the fabric's routes attracts packets that are decapsulated
	// into an empty VRF and dropped.
	Withhold bool
	// Drain also stops announcing the tenant VRFs' routes into the fabric
	// (type-5): the fabric and the exits send nothing to a drained gateway,
	// its partner carries everything (planned maintenance).
	Drain bool
	// Aggregates are the active aggregates (AggregateKey): those with more
	// specific routes from the own partition's fabric in their range. Only
	// they are announced, so the same list works on all gateways.
	Aggregates map[string]bool
	// FabricGroups are the base config's neighbor-groups of the EVPN
	// sessions into the fabric; open-dci binds its policies to them.
	FabricGroups []string
	// Interfaces maps the base config's unnumbered sessions to their
	// neighbor-group. open-dci activates the VPN address families in the
	// groups of peers[].interface.
	Interfaces map[string]string
	// FabricRTs are the route targets seen on the fabric's type-5 routes per
	// VNI. zebra-rs imports by exact route target, while auto-derived ones
	// carry the ASN of each leaf, so they have to be listed.
	FabricRTs map[uint32][]string
	// TransportRTs are the route targets the base config exports the
	// transport VRF's routes with (only with transport.vrf).
	TransportRTs []string
}

// AggregateKey identifies an aggregate of a VRF in Identity.Aggregates.
func AggregateKey(vrf string, p netip.Prefix) string { return vrf + " " + p.String() }

// Names of the policies and sets open-dci renders; they all start with "DCI-".
const (
	// FabricInPolicy and FabricOutPolicy filter the sessions to the exits,
	// which carry all address families.
	FabricInPolicy  = "DCI-FABRIC-IN"
	FabricOutPolicy = "DCI-FABRIC-OUT"
	// VPNInPolicy and VPNOutPolicy filter the direct sessions to remote gateways.
	VPNInPolicy  = "DCI-VPN-IN"
	VPNOutPolicy = "DCI-VPN-OUT"
	// SelfList matches routes the gateway originates (empty AS path).
	SelfList = "DCI-SELF"
	// AnyRTList matches every route with a route target, i.e. EVPN and VPN
	// routes but no plain unicast ones.
	AnyRTList = "DCI-ANY-RT"
	// NetworksList holds the route targets of all networks.
	NetworksList = "DCI-NETWORKS"
	// SOOList holds the gateway's site of origin: set on every type-5 route
	// a tenant VRF announces, refused on everything it receives.
	SOOList = "DCI-SOO"
	// TransportList holds the transport VRF's route targets.
	TransportList = "DCI-TRANSPORT"
	// FromFabricList marks what a tenant VRF exports into the VPN: the exits
	// get only that, never a VPN route another exit sent (no transit).
	FromFabricList = "DCI-FROM-FABRIC"
	// FromVPNList marks what a tenant VRF imported from the VPN (for status).
	FromVPNList = "DCI-FROM-VPN"
	// DefaultSet matches the default routes.
	DefaultSet = "DCI-DEFAULT"
)

// The policies of a tenant VRF: what it imports from the VPN, exports into it
// (the allowlist) and announces to the fabric as type-5.
func ImportPolicy(vrf string) string    { return "DCI-IMPORT-" + vrf }
func ExportPolicy(vrf string) string    { return "DCI-EXPORT-" + vrf }
func AdvertisePolicy(vrf string) string { return "DCI-ADV-" + vrf }

// FromVPN and FromFabric are the large communities of FromVPNList and
// FromFabricList.
func FromVPN(asn uint32) string    { return fmt.Sprintf("%d:0:2", asn) }
func FromFabric(asn uint32) string { return fmt.Sprintf("%d:0:3", asn) }

// NetworkSet is the prefix-set of a network's allowlist.
func NetworkSet(vrf string) string { return "DCI-" + vrf }

// DefaultImportLocalPref puts an imported default route behind one from the
// own fabric (local preference 100).
const DefaultImportLocalPref = 50

// OwnFabricRT is the auto-derived route target of the gateway's own type-5
// routes: the ASN's low 16 bits and the VNI, as FRR derives it.
func OwnFabricRT(asn, vni uint32) string { return fmt.Sprintf("%d:%d", asn&0xffff, vni) }

// RouterMAC is the MAC address of the gateway's tenant bridges, announced as
// the EVPN router MAC: locally administered, and unique per router ID (the
// partner gateway needs another one). One address for all VNIs is fine, each
// has its own bridge.
func RouterMAC(routerID string) string {
	a := netip.MustParseAddr(routerID).As4()
	return fmt.Sprintf("02:dc:%02x:%02x:%02x:%02x", a[0], a[1], a[2], a[3])
}

// Render returns the configuration open-dci adds for cfg, one line per leaf.
func Render(cfg *config.Config, id Identity) ([]string, error) {
	if id.ASN == 0 || id.RouterID == "" {
		return nil, fmt.Errorf("BGP ASN and router-id are unknown: set gateway.asn/gateway.routerID or let open-dci discover them from zebra-rs")
	}
	soo, err := cfg.SiteOfOriginFor(id.ASN)
	if err != nil {
		return nil, err
	}
	r := &renderer{cfg: cfg, id: id}
	r.sets(soo)
	r.fabricPolicies()
	if slices.ContainsFunc(cfg.Peers, func(p config.Peer) bool { return p.Interface == "" }) {
		r.vpnPolicies()
	}
	r.set("segment-routing locator %s prefix %s", config.LocatorName, cfg.Gateway.Locator)
	for _, n := range cfg.Networks {
		r.vrfPolicies(n)
		r.network(n)
	}
	r.transport()
	r.peers()
	// Announce changes at once (default: every 30 s). It has to be set after
	// the peers exist: zebra-rs gives the value to those, new ones start with
	// the default, and the VPN families ignore a neighbor's own
	// advertisement-interval. So it doesn't belong in the base config.
	r.set("router bgp timer adv-interval ebgp 0")
	for _, g := range id.FabricGroups {
		if slices.ContainsFunc(cfg.Peers, func(p config.Peer) bool { return p.Interface != "" && id.Interfaces[p.Interface] == g }) {
			r.set("router bgp neighbor-group %s afi-safi vpnv4 enabled true", g)
			r.set("router bgp neighbor-group %s afi-safi vpnv6 enabled true", g)
		}
		r.set("router bgp neighbor-group %s policy in %s", g, FabricInPolicy)
		r.set("router bgp neighbor-group %s policy out %s", g, FabricOutPolicy)
	}
	return r.lines, nil
}

type renderer struct {
	cfg   *config.Config
	id    Identity
	lines []string
}

func (r *renderer) set(format string, a ...any) {
	r.lines = append(r.lines, "set "+fmt.Sprintf(format, a...))
}

func (r *renderer) sets(soo string) {
	r.set("as-path-set %s members ^$", SelfList)
	r.set("ext-community-set %s members rt:.*", AnyRTList)
	r.set("ext-community-set %s members soo:%s", SOOList, soo)
	for _, rt := range r.id.TransportRTs {
		r.set("ext-community-set %s members rt:%s", TransportList, rt)
	}
	r.set("large-community-set %s members %s", FromFabricList, FromFabric(r.id.ASN))
	r.set("large-community-set %s members %s", FromVPNList, FromVPN(r.id.ASN))
	needDefault, rts := false, map[string]bool{}
	for _, n := range r.cfg.Networks {
		name := NetworkSet(n.VRF)
		if !rts[n.RouteTarget] {
			rts[n.RouteTarget] = true
			r.set("ext-community-set %s members rt:%s", NetworksList, n.RouteTarget)
		}
		v4, v6 := n.PrefixRules()
		for _, p := range append(v4, v6...) {
			r.prefix(name, p)
		}
		needDefault = needDefault || n.DefaultRoute != ""
	}
	if needDefault {
		r.set("prefix-set %s prefixes 0.0.0.0/0 eq 0", DefaultSet)
		r.set("prefix-set %s prefixes ::/0 eq 0", DefaultSet)
	}
}

// prefix renders an allowlist rule. A bare prefix also matches more specific
// ones in zebra-rs, so an exact match needs "eq".
func (r *renderer) prefix(set string, p config.PrefixRule) {
	if p.Ge == 0 && p.Le == 0 {
		r.set("prefix-set %s prefixes %s eq %d", set, p.Prefix, p.Prefix.Bits())
		return
	}
	if p.Ge != 0 {
		r.set("prefix-set %s prefixes %s ge %d", set, p.Prefix, p.Ge)
	}
	if p.Le != 0 {
		r.set("prefix-set %s prefixes %s le %d", set, p.Prefix, p.Le)
	}
}

// fabricPolicies filter the sessions to the exits, all address families at
// once (a neighbor-group has one policy per direction). They only decide what
// may cross the session; the allowlists are the tenant VRFs' own policies.
func (r *renderer) fabricPolicies() {
	in := func(format string, a ...any) { r.set("policy "+FabricInPolicy+" entry "+format, a...) }
	// what a gateway of this partition announced stays out
	in("10 match ext-community %s", SOOList)
	in("10 action deny")
	for i, t := range []string{"macip", "multicast", "prefix"} {
		in("%d match evpn route-type %s", 20+i, t)
		in("%d action permit", 20+i)
	}
	r.acceptVPN(FabricInPolicy)
	// other VPN and EVPN routes
	in("40 match ext-community %s", AnyRTList)
	in("40 action deny")
	in("50 action permit")

	out := func(format string, a ...any) { r.set("policy "+FabricOutPolicy+" entry "+format, a...) }
	if len(r.id.TransportRTs) > 0 {
		// the own locator in the DCI network
		out("10 match as-path %s", SelfList)
		out("10 match ext-community %s", TransportList)
		out("10 action permit")
	}
	// an entry of its own: zebra-rs can't delete anything below "entry N set"
	if r.id.Drain {
		out("20 match evpn route-type prefix")
		out("20 action deny")
	}
	// the other partitions' routes, as the tenant VRFs announce them
	out("30 match evpn route-type prefix")
	out("30 match ext-community %s", SOOList)
	out("30 action permit")
	r.sendVPN(FabricOutPolicy)
	// no transit of anything else, and no type-3 routes
	out("50 match ext-community %s", AnyRTList)
	out("50 action deny")
	// VTEP, locator and loopback
	out("60 match as-path %s", SelfList)
	out("60 action permit")
}

// acceptVPN lets in the VPN routes of the networks. The mark of FromFabricList
// is the gateway's own: a received one must not get past sendVPN.
func (r *renderer) acceptVPN(policy string) {
	r.set("policy %s entry 30 match ext-community %s", policy, NetworksList)
	r.set("policy %s entry 30 set large-community name %s", policy, FromFabricList)
	r.set("policy %s entry 30 set large-community delete", policy)
	r.set("policy %s entry 30 action permit", policy)
}

// sendVPN lets out what the tenant VRFs exported.
func (r *renderer) sendVPN(policy string) {
	r.set("policy %s entry 40 match large-community %s", policy, FromFabricList)
	r.set("policy %s entry 40 set large-community name %s", policy, FromFabricList)
	r.set("policy %s entry 40 set large-community delete", policy)
	r.set("policy %s entry 40 action permit", policy)
}

// vpnPolicies filter the direct sessions to remote gateways.
func (r *renderer) vpnPolicies() {
	r.set("policy %s entry 10 match ext-community %s", VPNInPolicy, SOOList)
	r.set("policy %s entry 10 action deny", VPNInPolicy)
	r.acceptVPN(VPNInPolicy)
	r.sendVPN(VPNOutPolicy)
}

// vrfPolicies are a tenant VRF's own policies. Everything they don't permit is
// denied by their end.
func (r *renderer) vrfPolicies(n config.Network) {
	vpn := func(policy string, nr int, prefixes, mark string) {
		r.set("policy %s entry %d match prefix-set %s", policy, nr, prefixes)
		r.set("policy %s entry %d set large-community name %s", policy, nr, mark)
		r.set("policy %s entry %d set large-community additive", policy, nr)
		r.set("policy %s entry %d action permit", policy, nr)
	}
	in, out, adv := ImportPolicy(n.VRF), ExportPolicy(n.VRF), AdvertisePolicy(n.VRF)
	vpn(in, 20, NetworkSet(n.VRF), FromVPNList)
	// a remote partition's route that came back through the own fabric
	r.set("policy %s entry 10 match ext-community %s", out, SOOList)
	r.set("policy %s entry 10 action deny", out)
	vpn(out, 20, NetworkSet(n.VRF), FromFabricList)
	switch n.DefaultRoute {
	case config.DefaultImport:
		vpn(in, 30, DefaultSet, FromVPNList)
		r.set("policy %s entry 30 set local-preference set %d", in, DefaultImportLocalPref)
	case config.DefaultExport:
		vpn(out, 30, DefaultSet, FromFabricList)
	}
	// the own aggregates stay out of the fabric, it has the host routes
	r.set("policy %s entry 10 match as-path %s", adv, SelfList)
	r.set("policy %s entry 10 action deny", adv)
	// the site of origin replaces the communities the route brought along (its
	// DCI route target, the source partition's ones); zebra-rs adds the route
	// target of the fabric afterwards
	r.set("policy %s entry 20 set ext-community name %s", adv, SOOList)
	r.set("policy %s entry 20 set large-community name %s", adv, FromVPNList)
	r.set("policy %s entry 20 set large-community delete", adv)
	r.set("policy %s entry 20 action permit", adv)
}

func (r *renderer) network(n config.Network) {
	own := OwnFabricRT(r.id.ASN, n.VNI)
	r.set("vrf %s evpn route-target export %s", n.VRF, own)
	imports := append([]string{own}, r.id.FabricRTs[n.VNI]...)
	slices.Sort(imports)
	for _, rt := range slices.Compact(imports) {
		r.set("vrf %s evpn route-target import %s", n.VRF, rt)
	}
	for _, af := range []string{"ipv4", "ipv6"} {
		for _, dir := range []string{"export", "import"} {
			r.set("vrf %s %s route-target %s %s", n.VRF, af, dir, n.RouteTarget)
		}
	}
	v := fmt.Sprintf("router bgp vrf %s ", n.VRF)
	r.set("%srd %s", v, r.cfg.RDFor(n, r.id.RouterID))
	r.set("%sencapsulation srv6", v)
	r.set("%ssegment-routing srv6 function %d", v, n.SID)
	r.set("%sgateway-pe true", v)
	r.set("%safi-safi evpn l3vni %d", v, n.VNI)
	r.set("%safi-safi evpn router-mac %s", v, RouterMAC(r.id.RouterID))
	r.set("%safi-safi evpn advertise-ipv4 true", v)
	r.set("%safi-safi evpn advertise-ipv6 true", v)
	r.set("%safi-safi evpn policy export %s", v, AdvertisePolicy(n.VRF))
	v4, v6 := n.AggregatePrefixes()
	for _, f := range []struct {
		af string
		ps []netip.Prefix
	}{{"ipv4", v4}, {"ipv6", v6}} {
		r.set("%safi-safi %s policy import %s", v, f.af, ImportPolicy(n.VRF))
		r.set("%safi-safi %s policy export %s", v, f.af, ExportPolicy(n.VRF))
		for _, p := range f.ps {
			if r.id.Aggregates[AggregateKey(n.VRF, p)] {
				r.set("%safi-safi %s network %s", v, f.af, p)
				// traffic to unused addresses in the range ends here
				r.set("router static vrf %s %s route %s nexthop blackhole", n.VRF, f.af, p)
			}
		}
	}
}

// transport announces the locator (and loopback) in the default VRF or the
// transport VRF, and drops traffic to unknown SIDs. The routes across the veth
// of a transport VRF are kernel routes (gateway.EnsureKernel): a static route
// with a link-local next hop can't name its interface in zebra-rs.
func (r *renderer) transport() {
	gw := r.cfg.Gateway
	r.set("router static ipv6 route %s nexthop blackhole", gw.Locator)
	r.set("router bgp segment-routing srv6 locator %s", config.LocatorName)
	if r.id.Withhold || r.id.Drain {
		return
	}
	at := "router bgp"
	if r.cfg.Transport.InVRF() {
		at += " vrf " + r.cfg.Transport.VRF
	}
	networks := []string{gw.Locator}
	if gw.Anycast() {
		networks = append(networks, gw.Loopback().String()+"/128")
	}
	for _, n := range networks {
		r.set("%s afi-safi ipv6 network %s", at, n)
		if !r.cfg.Transport.InVRF() {
			// zebra-rs holds the prefix back until a session has delivered
			// its EVPN routes (End-of-RIB), and withdraws it at once when
			// none is left. Not available for the networks of a VRF.
			r.set("%s afi-safi ipv6 network %s wait-for evpn", at, n)
		}
	}
}

// peers are the direct VPN sessions to remote gateways, between loopbacks. The
// ones to the exits (peers[].interface) are the base config's.
func (r *renderer) peers() {
	for _, p := range r.cfg.Peers {
		if p.Interface != "" {
			continue
		}
		n := fmt.Sprintf("router bgp neighbor %s ", p.Address)
		r.set("%sremote-as %d", n, p.ASN)
		r.set("%supdate-source %s", n, r.cfg.Gateway.Loopback())
		if p.ASN != r.id.ASN {
			r.set("%sebgp-multihop 16", n)
		}
		r.set("%sbfd enabled false", n) // single-hop BFD guards the uplinks
		r.set("%safi-safi ipv4 enabled false", n)
		for _, af := range []string{"vpnv4", "vpnv6"} {
			r.set("%safi-safi %s enabled true", n, af)
			r.set("%safi-safi %s policy in %s", n, af, VPNInPolicy)
			r.set("%safi-safi %s policy out %s", n, af, VPNOutPolicy)
		}
		r.set("%senabled true", n)
	}
}
