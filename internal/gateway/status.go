package gateway

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/vishvananda/netlink"

	"github.com/mwindower/open-dci/internal/config"
	"github.com/mwindower/open-dci/internal/kernel"
	"github.com/mwindower/open-dci/internal/zebra"
)

// Status is the operational view of a gateway.
type Status struct {
	ASN          uint32
	RouterID     string
	Loopback     string
	Locator      string
	MissingLines int // drift: desired lines not in the running config
	// Announced: locator and loopback are announced; if not, WithheldReason
	// says why (the gateway waits for the fabric's EVPN routes)
	Announced      bool
	WithheldReason string `json:",omitempty"`
	// Drained: withdrawn on purpose (open-dci drain), counts as healthy
	Drained bool
	// Withdrawn: why open-dci run withdrew the gateway (unhealthy)
	Withdrawn string `json:",omitempty"`
	// Health: the data-plane checks open-dci run withdraws on
	Health   Health
	Kernel   KernelStatus
	Peers    []PeerStatus
	Networks []NetworkStatus
	// API: the networks set through the API, if it is enabled
	API *APIStatus `json:",omitempty"`
}

type KernelStatus struct {
	TransportVRF  string // "" = default VRF: the fields below are not used
	VethUp        bool
	DCIPathMTU    int // smallest MTU on the transport VRF's bridge/vxlan/SVI
	RequiredMTU   int
	LocalRuleLast bool
	StrictMode    string
	// Filter: the ingress filter's rules and their drop counters
	Filter         []kernel.FilterCounter
	FilterRequired int
	Err            string `json:",omitempty"`
}

type PeerStatus struct {
	Address, State, Uptime string
	ASN                    uint32
	// accepted / sent prefixes per address family
	V4Accepted, V4Sent, V6Accepted, V6Sent int
}

type NetworkStatus struct {
	VRF, RouteTarget, RD string
	// Group: the source's name for the network ("" = from the config file)
	Group         string `json:",omitempty"`
	SID, Behavior string
	// VNI and the state of the L3VNI: "Up" once its devices are and zebra-rs has
	// bound it to the VRF
	VNI        uint32
	L3VNIState string
	// local = learned in this partition (exported), remote = imported via VPN
	LocalV4, LocalV6, RemoteV4, RemoteV6 int
	// Routes lists the prefixes (status --routes)
	Routes *Routes `json:",omitempty"`
}

// Status collects the gateway's operational state from zebra-rs and the kernel.
// For the networks routes selects (see SelectNetworks) it lists the routes.
func (g *Gateway) Status(routes string) (*Status, error) {
	withRoutes, err := SelectNetworks(g.Config, routes)
	if err != nil {
		return nil, err
	}
	_, plan, err := g.Plan()
	if err != nil {
		return nil, err
	}
	st := &Status{
		ASN:            plan.Identity.ASN,
		RouterID:       plan.Identity.RouterID,
		Loopback:       g.Config.Gateway.Loopback().String(),
		Locator:        g.Config.Gateway.Locator,
		MissingLines:   len(plan.Missing),
		Announced:      plan.Readiness.Ready,
		WithheldReason: plan.Readiness.Reason,
		Drained:        plan.Drained,
		Withdrawn:      plan.Withdrawn.Reason,
		Health:         g.checkHealth(plan.Identity.RouterID, true),
		Kernel:         g.kernelStatus(),
	}

	if g.api != nil {
		api := g.apiStatus
		blocked := g.Blocked()
		api.Networks -= len(blocked)
		api.Skipped = append(slices.Clone(api.Skipped), blocked...)
		st.API = &api
	}
	if reason := g.locatorHeld(); st.Announced && reason != "" {
		st.Announced, st.WithheldReason = false, reason
	}
	peers, _ := g.bgpPeers()
	for _, p := range g.Config.Peers {
		ps := PeerStatus{Address: p.Neighbor(), ASN: p.ASN, State: "unknown"}
		for _, n := range peers[afVPNv4] {
			if n.Neighbor == p.Neighbor() {
				ps.ASN, ps.State, ps.Uptime, ps.V4Accepted, ps.V4Sent = n.RemoteAS, n.State, n.UpDown, n.Received, n.Sent
			}
		}
		for _, n := range peers[afVPNv6] {
			if n.Neighbor == p.Neighbor() {
				ps.V6Accepted, ps.V6Sent = n.Received, n.Sent
			}
		}
		st.Peers = append(st.Peers, ps)
	}

	behaviors := g.sids()
	vnis, _ := g.zebraVNIs()
	var evpn []evpnRoute
	if len(withRoutes) > 0 {
		_ = g.Zebra.ShowJSON("show bgp evpn", &evpn)
	}

	for _, n := range g.Config.Networks {
		ns := NetworkStatus{VRF: n.VRF, RouteTarget: n.RouteTarget, RD: g.Config.RDFor(n, st.RouterID), Group: n.Group}
		if sid := g.Config.SIDAddr(n); behaviors[sid] != "" {
			ns.SID, ns.Behavior = sid.String(), behaviors[sid]
		}
		ns.VNI, ns.L3VNIState = n.VNI, g.l3vniState(n, st.RouterID, vnis)
		v4, v6 := g.vrfTable(n.VRF, "ipv4"), g.vrfTable(n.VRF, "ipv6")
		ns.LocalV4, ns.RemoteV4 = tallyRoutes(v4, st.ASN)
		ns.LocalV6, ns.RemoteV6 = tallyRoutes(v6, st.ASN)
		if slices.ContainsFunc(withRoutes, func(w config.Network) bool { return w.VRF == n.VRF }) {
			installed, _ := kernel.TableRoutes(n.Table)
			ns.Routes = networkRoutes(n, st.ASN, append(v4, v6...), installed, evpn)
		}
		st.Networks = append(st.Networks, ns)
	}
	return st, nil
}

// sids returns the behaviors of the SIDs zebra-rs allocated.
func (g *Gateway) sids() map[netip.Addr]string {
	var out struct {
		Entries []struct {
			SID      netip.Addr `json:"sid"`
			Behavior string     `json:"behavior"`
		} `json:"entries"`
	}
	_ = g.Zebra.ShowJSON("show segment-routing srv6 sid", &out)
	m := map[netip.Addr]string{}
	for _, e := range out.Entries {
		m[e.SID] = e.Behavior
	}
	return m
}

// zebraVNIs returns the L3VNIs zebra-rs found in the kernel, with their VRF.
func (g *Gateway) zebraVNIs() (map[uint32]string, error) {
	var out struct {
		VNIs []struct {
			VNI    uint32 `json:"vni"`
			Type   string `json:"type"`
			Kernel bool   `json:"kernel"`
			VRF    string `json:"tenant_vrf"`
		} `json:"vnis"`
	}
	if err := g.Zebra.ShowJSON("show evpn vni all", &out); err != nil {
		return nil, err
	}
	m := map[uint32]string{}
	for _, v := range out.VNIs {
		if v.Type == "L3" && v.Kernel {
			m[v.VNI] = v.VRF
		}
	}
	return m, nil
}

// l3vniState is "Up" when the L3VNI's devices are and zebra-rs has bound it
// to the network's VRF, "missing" if its devices are not in place.
func (g *Gateway) l3vniState(n config.Network, routerID string, vnis map[uint32]string) string {
	for _, v := range l3vnis(g.Config, zebra.Identity{RouterID: routerID}) {
		if v.VNI == n.VNI && !kernel.L3VNIUp(v) {
			return "missing"
		}
	}
	if vnis[n.VNI] != n.VRF {
		return "Down"
	}
	return "Up"
}

// vrfRoute is a path in a VRF's BGP table ("show bgp vrf X [ipv6]").
type vrfRoute struct {
	Prefix    string `json:"prefix"`
	Valid     bool   `json:"valid"`
	Best      bool   `json:"best"`
	NextHop   string `json:"next_hop"`
	Weight    int    `json:"weight"`
	ASPath    string `json:"as_path"`
	LargeComm string `json:"large_community"`
}

// remote: the route came from the VPN, which the VRF's import policy marks.
func (r vrfRoute) remote(asn uint32) bool {
	return slices.Contains(strings.Fields(r.LargeComm), zebra.FromVPN(asn))
}

// vrfTable reads a VRF's BGP table; nil if zebra-rs can't be asked.
func (g *Gateway) vrfTable(vrf, afi string) []vrfRoute {
	cmd := "show bgp vrf " + vrf
	if afi == "ipv6" {
		cmd += " ipv6"
	}
	var t []vrfRoute
	if err := g.Zebra.ShowJSON(cmd, &t); err != nil {
		return nil
	}
	return t
}

// tallyRoutes counts the prefixes with a best path by origin. A prefix with a
// local and a remote path counts as local, which is preferred.
func tallyRoutes(routes []vrfRoute, asn uint32) (local, remote int) {
	isLocal := map[string]bool{}
	for _, r := range routes {
		if r.Best {
			isLocal[r.Prefix] = isLocal[r.Prefix] || !r.remote(asn)
		}
	}
	for _, l := range isLocal {
		if l {
			local++
		} else {
			remote++
		}
	}
	return local, remote
}

func (g *Gateway) kernelStatus() KernelStatus {
	ks := KernelStatus{TransportVRF: g.Config.Transport.VRF, RequiredMTU: g.Config.Transport.MTU}
	ks.StrictMode, _ = kernel.GetSysctl("net.vrf.strict_mode")
	ks.Filter, _ = kernel.FilterCounters(FilterTable)
	ks.FilterRequired = len(FilterRules(g.Config))
	if !g.Config.Transport.InVRF() {
		return ks
	}
	if l, err := netlink.LinkByName(g.Config.Transport.Veth); err == nil {
		ks.VethUp = l.Attrs().OperState == netlink.OperUp
	}
	if p, err := kernel.FindVNIPath(g.Config.Transport.VRF); err == nil {
		ks.DCIPathMTU = p.MinMTU()
	} else {
		ks.Err = err.Error()
	}
	ks.LocalRuleLast, _ = kernel.LocalRuleLast()
	return ks
}

// Healthy reports whether everything open-dci is responsible for is in place.
func (s *Status) Healthy() bool { return len(s.Problems()) == 0 }

// Warnings lists what needs attention but doesn't make the gateway
// unhealthy: API networks that can't be applied.
func (s *Status) Warnings(now time.Time) []string {
	if s.API == nil {
		return nil
	}
	var out []string
	for _, sk := range s.API.Skipped {
		out = append(out, fmt.Sprintf("api: %s (%s) not applied: %s", sk.VRF, sk.Group, sk.Reason))
	}
	return out
}

// Problems lists what is not in place, empty if the gateway is healthy.
func (s *Status) Problems() []string {
	var out []string
	add := func(format string, a ...any) { out = append(out, fmt.Sprintf(format, a...)) }
	k := s.Kernel
	if s.MissingLines > 0 {
		add("config: %d line(s) missing", s.MissingLines)
	}
	if !s.Announced && !s.Drained {
		add("locator withheld: %s", s.WithheldReason)
	}
	if !s.Health.OK {
		add("unhealthy: %s", s.Health.Reason)
	}
	if k.StrictMode != "1" {
		add("net.vrf.strict_mode is %q, not 1", k.StrictMode)
	}
	if len(k.Filter) != k.FilterRequired {
		add("ingress filter: %d of %d rules", len(k.Filter), k.FilterRequired)
	}
	if k.TransportVRF != "" {
		if !k.VethUp {
			add("transport: veth down")
		}
		if k.DCIPathMTU < k.RequiredMTU {
			add("transport: path MTU %d below %d", k.DCIPathMTU, k.RequiredMTU)
		}
		if !k.LocalRuleLast {
			add("transport: the local ip rule is not behind l3mdev")
		}
	}
	for _, p := range s.Peers {
		if p.State != "Established" {
			add("peer %s: %s", p.Address, p.State)
		}
	}
	for _, n := range s.Networks {
		switch {
		case n.SID == "":
			add("%s: no SID", n.VRF)
		case n.L3VNIState != "Up":
			add("%s: L3VNI %d %s", n.VRF, n.VNI, n.L3VNIState)
		}
	}
	return out
}
