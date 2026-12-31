// Package bench measures how many packets per second a gateway's kernel data
// path forwards (docs/throughput.md). The device under test (DUT) is a gateway
// without a routing daemon: open-dci's own code provisions the tenant VRFs, the
// ingress filter and, in DCI network mode, the veth; the routes FRR or zebra-rs
// would install are static. A generator sends VXLAN from the "fabric" and SRv6 from the "remote
// gateway" to it, both over the same port, as on a real gateway.
package bench

import (
	"fmt"
	"net/netip"
	"strings"

	"github.com/mwindower/open-dci/internal/config"
)

// The addresses follow the lab's partition A (local) and B (remote).
const (
	locatorBlock  = "fd00:dc1::/32"
	localLocator  = "fd00:dc1:a::/48"
	localLoopback = "fd00:dc1:ff::a1"
	remoteLocator = "fd00:dc1:b::/48"
	remoteGateway = "fd00:dc1:ff::b1"

	dutVTEP  = "10.0.0.16"
	leafVTEP = "10.0.0.11"
	exitVTEP = "10.0.0.14" // DCI network mode: the exit's VTEP

	dciVRF, dciTable, dciVLAN, dciVNI = "vrf104100", 1001, 1001, 104100

	localNet  = "10.1.0.0/16" // the tenants' hosts, the same in every tenant VRF
	remoteNet = "10.2.0.0/16"

	firstVNI = 2001 // tenant i has VNI, table and SID function firstVNI+i (the DCI VRF has table 1001)

	// MaxTenants per DUT
	MaxTenants = 4000
)

// Locally administered MACs of the fabric's routers (the generator plays them).
var (
	leafMAC = mac{0x02, 0, 0, 0, 0, 0x11}
	exitMAC = mac{0x02, 0, 0, 0, 0, 0x14}
)

type mac [6]byte

func (m mac) String() string {
	return fmt.Sprintf("%02x:%02x:%02x:%02x:%02x:%02x", m[0], m[1], m[2], m[3], m[4], m[5])
}

// Mode is the transport mode of the gateway.
type Mode string

const (
	ModeDefault Mode = "default" // SRv6 transport in the default VRF
	ModeDCI     Mode = "dci"     // in a DCI network (EVPN VRF)
)

// ParseMode validates a mode's name.
func ParseMode(s string) (Mode, error) {
	switch m := Mode(s); m {
	case ModeDefault, ModeDCI:
		return m, nil
	}
	return "", fmt.Errorf("mode %q: want %s or %s", s, ModeDefault, ModeDCI)
}

// RouteStyle is how the routing daemon installs its routes in the kernel.
type RouteStyle string

const (
	RoutesFRR   RouteStyle = "frr"      // next hops in the routes (FRR without nexthop groups, as in the lab)
	RoutesZebra RouteStyle = "zebra-rs" // nexthop objects and groups
)

// ParseRouteStyle validates a style's name.
func ParseRouteStyle(s string) (RouteStyle, error) {
	switch r := RouteStyle(s); r {
	case RoutesFRR, RoutesZebra:
		return r, nil
	}
	return "", fmt.Errorf("routes %q: want %s or %s", s, RoutesFRR, RoutesZebra)
}

func tenantVNI(i int) uint32  { return uint32(firstVNI + i) }
func bridgeName(i int) string { return fmt.Sprintf("dcibr%d", tenantVNI(i)) }
func vxlanName(i int) string  { return fmt.Sprintf("dcivx%d", tenantVNI(i)) }
func vrfName(i int) string    { return fmt.Sprintf("vrf%d", tenantVNI(i)) }

// sid returns tenant i's End.DT46 SID in a locator (/48, 16 function bits).
func sid(locator string, i int) netip.Addr {
	a := netip.MustParsePrefix(locator).Addr().As16()
	a[6], a[7] = byte(tenantVNI(i)>>8), byte(tenantVNI(i))
	return netip.AddrFrom16(a)
}

// gatewayConfig is the DUT's open-dci config, parsed and validated like a file.
func gatewayConfig(mode Mode, tenants int, uplink string) (*config.Config, error) {
	if tenants < 1 || tenants > MaxTenants {
		return nil, fmt.Errorf("tenants: %d, want 1 to %d", tenants, MaxTenants)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "gateway: {locator: %q, loopback: %q, locatorBlock: %q, vtep: %s, vxlanSources: [10.0.0.0/24]}\n",
		localLocator, localLoopback, locatorBlock, dutVTEP)
	if mode == ModeDCI {
		fmt.Fprintf(&b, "transport: {vrf: %s}\n", dciVRF)
	}
	fmt.Fprintf(&b, "peers: [{address: \"fd00:dc1:ff::e1\", asn: 4200000014}]\nnetworks:\n")
	for i := range tenants {
		fmt.Fprintf(&b, "  - {vrf: %s, vni: %d, routeTarget: \"65535:%d\", aggregates: [%s, %s]}\n",
			vrfName(i), tenantVNI(i), tenantVNI(i), localNet, remoteNet)
	}
	return config.Parse([]byte(b.String()))
}

// Info is what the generator needs to know about the DUT.
type Info struct {
	Mode    Mode     `json:"mode"`
	MAC     string   `json:"mac"`               // the uplink's
	RMACs   []string `json:"rmacs"`             // per tenant: its bridge's, the inner destination MAC
	DCIRMAC string   `json:"dciRmac,omitempty"` // the DCI network's SVI
	Kernel  string   `json:"kernel"`
	CPU     string   `json:"cpu"`
	Driver  string   `json:"driver"` // the uplink's, "veth" for a local run
}
