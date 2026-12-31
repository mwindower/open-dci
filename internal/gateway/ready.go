package gateway

import (
	"cmp"
	"time"
)

// The gateway announces its locator (and loopback) only while it can deliver
// what the locator attracts. After its EVPN sessions come up, the tenant VRFs
// are empty until the fabric's type-5 routes have arrived; a locator announced
// earlier makes the exits send packets that are decapsulated into an empty VRF
// and dropped (the lab measured 1.5-3 s of loss whenever a gateway's links
// came back). The anycast partner carries the traffic meanwhile.

// readySettle: a session counts as converged this long after it came up. It
// stands in for End-of-RIB, which zebra-rs doesn't show. In the default VRF
// zebra-rs itself waits for it on top ("network ... wait-for evpn").
const readySettle = 3 * time.Second

// readyPoll is how often Run checks readiness between reconciles, and
// readyDebounceN how many polls in a row must agree before it acts: a link flap
// withdraws the locator after ~1.5 s, before unnumbered sessions are back
// (they wait for router advertisements, ~3 s).
const (
	readyPoll      = 500 * time.Millisecond
	readyDebounceN = 3
)

// readyDebounce counts the readiness polls in a row that disagree with the
// gate. It lives as long as Run: a reconcile in between (the interval tick,
// a health change) must not restart the count, or the locator stays
// announced for twice the debounce after the sessions went down, long enough
// for them to come back and attract traffic into empty VRFs.
type readyDebounce struct{ n int }

// flip records one poll and tells whether the gate should take it.
func (d *readyDebounce) flip(ready, gate bool) bool {
	if ready == gate {
		d.n = 0
		return false
	}
	if d.n++; d.n < readyDebounceN {
		return false
	}
	d.n = 0
	return true
}

// Readiness tells whether the gateway may announce its locator, and why not.
type Readiness struct {
	Ready  bool
	Reason string // why not ready
}

// bgpPeer is a peer in one address family of "show bgp summary".
type bgpPeer struct {
	Neighbor        string `json:"neighbor"`
	RemoteAS        uint32 `json:"remote_as"`
	State           string `json:"session_state"`
	EstablishedMsec int64  `json:"established_msec"`
	UpDown          string `json:"up_down"`
	Received        int    `json:"pfx_rcvd"`
	Sent            int    `json:"pfx_sent"`
}

// Address families in "show bgp summary".
const (
	afEVPN  = "L2VPN EVPN"
	afVPNv4 = "VPNv4 Unicast"
	afVPNv6 = "VPNv6 Unicast"
)

// bgpPeers returns the BGP peers per address family.
func (g *Gateway) bgpPeers() (map[string][]bgpPeer, error) {
	var sum struct {
		AFs []struct {
			Name  string    `json:"afi_safi"`
			Peers []bgpPeer `json:"peers"`
		} `json:"afi_safis"`
	}
	if err := g.Zebra.ShowJSON("show bgp summary", &sum); err != nil {
		return nil, err
	}
	out := map[string][]bgpPeer{}
	for _, af := range sum.AFs {
		out[af.Name] = af.Peers
	}
	return out, nil
}

// evpnReady: at least one EVPN session has been established for readySettle.
func evpnReady(peers []bgpPeer) Readiness {
	if len(peers) == 0 {
		return Readiness{Reason: "no EVPN neighbors"}
	}
	waiting := false
	for _, p := range peers {
		if p.State != "Established" {
			continue
		}
		if time.Duration(p.EstablishedMsec)*time.Millisecond >= readySettle {
			return Readiness{Ready: true}
		}
		waiting = true
	}
	if waiting {
		return Readiness{Reason: "waiting for the fabric's EVPN routes"}
	}
	return Readiness{Reason: "no established EVPN session"}
}

// readiness evaluates the EVPN sessions. If zebra-rs can't be asked, the last
// known state stays: a failed query is no reason to withdraw, nor to announce.
func (g *Gateway) readiness() Readiness {
	peers, err := g.bgpPeers()
	if err != nil {
		r := g.lastReadiness
		if !r.Ready {
			r.Reason = err.Error()
		}
		return r
	}
	g.lastReadiness = evpnReady(peers[afEVPN])
	return g.lastReadiness
}

// locatorHeld says why zebra-rs holds back the locator open-dci configured
// ("wait-for evpn"), "" if it doesn't.
func (g *Gateway) locatorHeld() string {
	var networks []struct {
		Prefix    string `json:"prefix"`
		Announced bool   `json:"announced"`
		Reason    string `json:"reason"`
	}
	if err := g.Zebra.ShowJSON("show bgp network", &networks); err != nil {
		return ""
	}
	for _, n := range networks {
		if n.Prefix == g.Config.Gateway.Locator && !n.Announced {
			return cmp.Or(n.Reason, "held back by zebra-rs")
		}
	}
	return ""
}
