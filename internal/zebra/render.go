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
	"hash/fnv"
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
	FabricInPolicy  = "DCI-FABRIC-IN"
	FabricOutPolicy = "DCI-FABRIC-OUT"
	VPNInPolicy     = "DCI-VPN-IN"
	VPNOutPolicy    = "DCI-VPN-OUT"
	// SelfList matches routes the gateway originates (empty AS path).
	SelfList = "DCI-SELF"
	// AnyRTList matches every route with a route target, i.e. EVPN and VPN
	// routes but no plain unicast ones.
	AnyRTList = "DCI-ANY-RT"
	// SOOList holds the gateway's site of origin: set on every type-5 route
	// it announces, refused on everything it receives.
	SOOList = "DCI-SOO"
	// TransportList holds the transport VRF's route targets.
	TransportList = "DCI-TRANSPORT"
	// FromFabricList and FromVPNList mark where a route entered the gateway.
	// Routes only cross from one side to the other: never back out where
	// they came from (e.g. from one exit to the other).
	FromFabricList = "DCI-FROM-FABRIC"
	FromVPNList    = "DCI-FROM-VPN"
	// DefaultSet matches the default routes.
	DefaultSet = "DCI-DEFAULT"
)

// FromVPN and FromFabric are the large communities of FromVPNList and
// FromFabricList.
func FromVPN(asn uint32) string    { return fmt.Sprintf("%d:0:2", asn) }
func FromFabric(asn uint32) string { return fmt.Sprintf("%d:0:3", asn) }

// NetworkSet is the prefix-set of a network's allowlist and the
// ext-community-set of its route target.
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

// firstTenantEntry: the policies' fixed entries come before all tenants'.
const firstTenantEntry = 1000

// entryNumbers numbers the tenants' policy entries by content, not by
// position: adding or removing a network never renumbers the others, so a
// change only touches the lines of its own network. The entries only permit
// and are mutually exclusive (route target), so their order doesn't matter.
// On a collision, the entries are served in sorted order and probe upwards.
func entryNumbers(keys []string) map[string]uint32 {
	const span = 1<<32 - 1 - firstTenantEntry
	sorted := slices.Clone(keys)
	slices.Sort(sorted)
	used := map[uint32]bool{}
	out := map[string]uint32{}
	for _, k := range slices.Compact(sorted) {
		h := fnv.New32a()
		h.Write([]byte(k))
		n := h.Sum32() % span
		for used[n] {
			n = (n + 1) % span
		}
		used[n] = true
		out[k] = firstTenantEntry + n
	}
	return out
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
	r.vpnPolicies()
	r.set("segment-routing locator %s prefix %s", config.LocatorName, cfg.Gateway.Locator)
	for _, n := range cfg.Networks {
		r.network(n)
	}
	r.transport()
	r.peers()
	// Announce changes at once (default: every 30 s). It has to be set in the
	// commit that creates the peers: zebra-rs gives the value to the peers that
	// exist then, new ones start with the default, and the VPN families ignore a
	// neighbor's own advertisement-interval. So it doesn't belong in the base config.
	r.set("router bgp timer adv-interval ebgp 0")
	for _, g := range id.FabricGroups {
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
	needDefault := false
	for _, n := range r.cfg.Networks {
		name := NetworkSet(n.VRF)
		r.set("ext-community-set %s members rt:%s", name, n.RouteTarget)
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

// fabricPolicies filter the sessions into the fabric, all address families at
// once (a neighbor-group has one policy per direction). An EVPN route is told
// from a unicast one by its route target: zebra-rs skips "match prefix-set"
// on EVPN routes and "match evpn" on unicast ones, and an entry with a skipped
// match applies to everything.
func (r *renderer) fabricPolicies() {
	in := func(format string, a ...any) { r.set("policy "+FabricInPolicy+" entry "+format, a...) }
	// what a gateway of this partition announced stays out
	in("10 match ext-community %s", SOOList)
	in("10 action deny")
	in("20 match ext-community %s", AnyRTList)
	in("20 set large-community name %s", FromFabricList)
	in("20 set large-community additive")
	in("20 action permit")
	in("30 action permit")

	out := func(format string, a ...any) { r.set("policy "+FabricOutPolicy+" entry "+format, a...) }
	if len(r.id.TransportRTs) > 0 {
		// the own locator in the DCI network
		out("10 match as-path %s", SelfList)
		out("10 match ext-community %s", TransportList)
		out("10 action permit")
	}
	// no transit: what came from the fabric doesn't go back into it
	out("20 match large-community %s", FromFabricList)
	out("20 action deny")
	// the own aggregates (the fabric has the host routes) and type-3 routes
	out("30 match as-path %s", SelfList)
	out("30 match ext-community %s", AnyRTList)
	out("30 action deny")
	// VTEP, locator and loopback
	out("40 match as-path %s", SelfList)
	out("40 action permit")
	// an entry of its own: zebra-rs can't delete anything below "entry N set",
	// so entry 50 couldn't lose its set lines for a drain
	if r.id.Drain {
		out("45 match ext-community %s", AnyRTList)
		out("45 action deny")
	}
	// the other partitions' routes, as type-5
	out("50 match ext-community %s", AnyRTList)
	out("50 set ext-community name %s", SOOList)
	out("50 set ext-community additive")
	out("50 set large-community name %s", FromVPNList)
	out("50 set large-community delete")
	out("50 action permit")
}

// vpnPolicies are the allowlists: a VPN route is only accepted or announced
// if a network's route target and prefixes match. Everything else is denied
// by the end of the policy.
func (r *renderer) vpnPolicies() {
	for _, p := range []string{VPNInPolicy, VPNOutPolicy} {
		r.set("policy %s entry 10 match ext-community %s", p, SOOList)
		r.set("policy %s entry 10 action deny", p)
	}
	r.set("policy %s entry 20 match large-community %s", VPNOutPolicy, FromVPNList)
	r.set("policy %s entry 20 action deny", VPNOutPolicy)
	var keys []string
	for _, n := range r.cfg.Networks {
		keys = append(keys, n.VRF, n.VRF+" default")
	}
	numbers := entryNumbers(keys)
	for _, n := range r.cfg.Networks {
		r.vpnIn(numbers[n.VRF], n, NetworkSet(n.VRF))
		r.vpnOut(numbers[n.VRF], n, NetworkSet(n.VRF))
		switch nr := numbers[n.VRF+" default"]; n.DefaultRoute {
		case config.DefaultImport:
			r.vpnIn(nr, n, DefaultSet)
			r.set("policy %s entry %d set local-preference set %d", VPNInPolicy, nr, DefaultImportLocalPref)
		case config.DefaultExport:
			r.vpnOut(nr, n, DefaultSet)
		}
	}
}

func (r *renderer) vpnIn(nr uint32, n config.Network, prefixes string) {
	e := fmt.Sprintf("policy %s entry %d ", VPNInPolicy, nr)
	r.set("%smatch ext-community %s", e, NetworkSet(n.VRF))
	r.set("%smatch prefix-set %s", e, prefixes)
	r.set("%sset large-community name %s", e, FromVPNList)
	r.set("%sset large-community additive", e)
	r.set("%saction permit", e)
}

func (r *renderer) vpnOut(nr uint32, n config.Network, prefixes string) {
	e := fmt.Sprintf("policy %s entry %d ", VPNOutPolicy, nr)
	r.set("%smatch ext-community %s", e, NetworkSet(n.VRF))
	r.set("%smatch prefix-set %s", e, prefixes)
	r.set("%sset large-community name %s", e, FromFabricList)
	r.set("%sset large-community delete", e)
	r.set("%saction permit", e)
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
	r.set("%sevpn l3vni %d", v, n.VNI)
	r.set("%sevpn router-mac %s", v, RouterMAC(r.id.RouterID))
	r.set("%sevpn advertise-ipv4 true", v)
	r.set("%sevpn advertise-ipv6 true", v)
	v4, v6 := n.AggregatePrefixes()
	for _, f := range []struct {
		af string
		ps []netip.Prefix
	}{{"ipv4", v4}, {"ipv6", v6}} {
		r.set("%safi-safi %s", v, f.af)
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
	r.set("%s afi-safi ipv6 network %s", at, gw.Locator)
	if gw.Anycast() {
		r.set("%s afi-safi ipv6 network %s/128", at, gw.Loopback())
	}
}

// peers are the VPN sessions, between loopbacks: zebra-rs has one policy for all
// address families of an unnumbered session.
func (r *renderer) peers() {
	for _, p := range r.cfg.Peers {
		n := fmt.Sprintf("router bgp neighbor %s ", p.Address)
		r.set("%sremote-as %d", n, p.ASN)
		r.set("%supdate-source %s", n, r.cfg.Gateway.VPNSourceAddr())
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
