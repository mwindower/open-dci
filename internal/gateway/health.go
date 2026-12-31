package gateway

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/mwindower/open-dci/internal/config"
	"github.com/mwindower/open-dci/internal/kernel"
)

// A gateway whose BGP sessions are fine can still be unable to forward: an
// L3VNI that isn't up, a SID that isn't installed, or no usable route to any remote gateway. Neither BGP nor BFD
// notice that, but the gateway does. Run checks its health every healthPoll and
// withdraws like a drain (locator and type-5 routes) after healthDown failed
// checks in a row; after healthUp good ones it announces again. Its anycast
// partner carries the traffic meanwhile.
const (
	healthPoll = 2 * time.Second
	healthDown = 2
	healthUp   = 3
)

// Health is the result of a health check; Reason says what is broken.
type Health struct {
	OK     bool
	Reason string `json:",omitempty"`
}

// transportVerdict: the own transport is broken only if no remote SID at all
// is reachable. Some unreachable ones are a remote partition's problem, and
// withdrawing everywhere because of it would take down every partition.
func transportVerdict(reachable map[netip.Addr]bool) Health {
	if len(reachable) == 0 {
		return Health{OK: true}
	}
	var dead []string
	for sid, ok := range reachable {
		if ok {
			return Health{OK: true}
		}
		dead = append(dead, sid.String())
	}
	return Health{Reason: "no remote SID reachable (" + strings.Join(dead, ", ") + ")"}
}

// checkHealth runs the checks once. all: every network counts (status);
// otherwise (Run's withdraw decision) a network counts only once it has
// passed its checks: a network that is still being provisioned (L3VNI not up
// yet, no SID yet) fails them for a few seconds, and both gateways of a pair
// provision it at the same time. Withdrawing for that would take the whole
// partition down whenever a network is added; status shows it instead.
func (g *Gateway) checkHealth(routerID string, all bool) Health {
	vnis, err := g.zebraVNIs()
	if err != nil {
		return Health{Reason: err.Error()}
	}
	g.pruneSettled()
	problem := ""
	block := netip.MustParsePrefix(g.Config.Gateway.LocatorBlock)
	reachable := map[netip.Addr]bool{}
	for _, n := range g.Config.Networks {
		if reason := g.networkProblem(n, routerID, vnis); reason != "" {
			if (all || g.settled[n.VRF]) && problem == "" {
				problem = reason
			}
			continue // a broken (or still provisioned) network has no SIDs to check
		}
		if g.settled == nil {
			g.settled = map[string]bool{}
		}
		g.settled[n.VRF] = true
		remote, err := kernel.EncapSIDs(n.Table)
		if err != nil {
			return Health{Reason: n.VRF + ": " + err.Error()}
		}
		for _, r := range remote {
			if _, done := reachable[r]; !done {
				reachable[r] = kernel.Reachable(r, g.Config.Transport.VRF, block)
			}
		}
	}
	if problem != "" {
		return Health{Reason: problem}
	}
	return transportVerdict(reachable)
}

// networkProblem checks one network's data plane; "" if it works.
func (g *Gateway) networkProblem(n config.Network, routerID string, vnis map[uint32]string) string {
	if st := g.l3vniState(n, routerID, vnis); st != "Up" {
		return fmt.Sprintf("%s: L3VNI %d %s", n.VRF, n.VNI, st)
	}
	if sid := g.Config.SIDAddr(n); !kernel.LocalSIDInstalled(sid) {
		return fmt.Sprintf("%s: SID %s not installed in the kernel", n.VRF, sid)
	}
	return ""
}

// pruneSettled forgets networks that are no longer configured: one that
// comes back (e.g. its label returns) is provisioned anew.
func (g *Gateway) pruneSettled() {
	configured := func(vrf string) bool {
		return slices.ContainsFunc(g.Config.Networks, func(n config.Network) bool { return n.VRF == vrf })
	}
	for vrf := range g.settled {
		if !configured(vrf) {
			delete(g.settled, vrf)
		}
	}
}
