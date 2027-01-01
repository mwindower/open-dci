// Package gateway turns a zebra-rs box attached to EVPN fabrics (a dedicated
// gateway, e.g. at the exit) into an open-dci gateway: it provisions the tenant
// VRFs as L3VNIs, applies the kernel part, adds the zebra-rs configuration and
// keeps both in place when the base system rewrites its own config.
package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/vishvananda/netlink"

	"github.com/mwindower/open-dci/internal/config"
	"github.com/mwindower/open-dci/internal/zebra"
)

// Gateway reconciles one gateway.
type Gateway struct {
	Config *config.Config
	Zebra  zebra.Vtyctl
	Log    *slog.Logger
	// StateFile remembers the last applied zebra-rs lines, so that lines
	// dropped from the config (networks, peers) can be removed again.
	StateFile string
	// SkipKernel leaves the kernel alone (render/diff on a non-gateway host).
	SkipKernel bool
	// mu guards the API store and the latest merged config (latest,
	// latestStatus), which API calls change; Run alone owns Config and
	// apiStatus and takes the latest over at the start of each round
	mu           sync.Mutex
	latest       *config.Config
	latestStatus APIStatus
	// api holds the networks set through the API (UseAPI); Config is then
	// the config file's (static) merged with them
	api       *APIStore
	static    *config.Config
	apiStatus APIStatus
	// screen: the API networks set aside this round (conflicts with the
	// kernel or zebra-rs) and the configs before and after (Config is screened
	// while unscreened is set)
	blocked, lastBlocked []config.Skipped
	unscreened, screened *config.Config
	// wake makes Run reconcile right after an API change
	wake chan struct{}
	// Monitor, if set, receives what Run does and the status after every
	// reconcile (metrics and health endpoint).
	Monitor *Monitor

	lastReadiness Readiness
	// gate is the debounced readiness Run renders with; nil outside Run
	gate       *Readiness
	lastLogged string
	// withdrawn is set by Run while the gateway is unhealthy: it announces
	// nothing, like a drained one
	withdrawn *Health
	routerID  string
	// fabric: what the last reading of the fabric's type-5 routes said, kept
	// when zebra-rs can't be asked
	fabric fabricState
	// settled: networks (VRFs) that passed their health checks once; only
	// these can make the gateway withdraw
	settled map[string]bool
}

// Result describes what a reconcile did.
type Result struct {
	Identity zebra.Identity
	Missing  []string // desired lines that were not in the running config
	Removed  []string // delete commands for stale lines
	Applied  bool     // missing lines were applied
	// Readiness decides whether locator and loopback are announced
	Readiness Readiness
	// Drained: announces nothing (open-dci drain)
	Drained bool
	// Withdrawn: Run found the gateway unhealthy and withdrew it (Reason)
	Withdrawn Health
}

// Plan computes the desired zebra-rs lines and their difference to the running
// configuration, without changing anything.
func (g *Gateway) Plan() (desired []string, res Result, err error) {
	if err := g.apiReady(); err != nil {
		return nil, res, err
	}
	running, err := g.Zebra.Running()
	if err != nil {
		return nil, res, fmt.Errorf("read running-config: %w", err)
	}
	base, err := zebra.DiscoverBase(running, g.Config.Transport.VRF)
	if err != nil {
		return nil, res, err
	}
	id, err := g.identity(base)
	if err != nil {
		return nil, res, err
	}
	g.screen(base)
	res.Readiness = g.readiness()
	if g.gate != nil {
		res.Readiness = *g.gate
	}
	id.Withhold = !res.Readiness.Ready
	withdrawn := g.withdrawn
	if withdrawn == nil && g.gate == nil {
		// not run itself: run may have withdrawn the gateway
		if reason, ok := g.withdrawnMarker(); ok {
			withdrawn = &Health{Reason: reason}
		}
	}
	id.Drain = g.Drained() || withdrawn != nil
	g.fabric = g.readFabric()
	id.Aggregates = g.fabric.Aggregates
	id.FabricRTs = stickyRTs(g.Config.Networks, g.fabric.RTs, base.ImportRTs)
	res.Drained = g.Drained()
	if withdrawn != nil {
		res.Withdrawn = *withdrawn
	}
	g.routerID = id.RouterID
	res.Identity = id
	desired, err = zebra.Render(g.Config, id)
	if err != nil {
		return nil, res, err
	}
	res.Missing = zebra.Missing(desired, running)
	if prev, err := os.ReadFile(g.StateFile); err == nil {
		res.Removed = zebra.Removals(zebra.Parse(string(prev)), running, desired)
	}
	return desired, res, nil
}

// Reconcile brings kernel and zebra-rs to the desired state once.
//
// Order: the kernel first (zebra-rs adopts the VRF devices it finds), then
// stale lines are removed and missing ones added in one atomic commit, then
// the devices of provisioned networks that are gone.
func (g *Gateway) Reconcile() (Result, error) {
	unlock, err := g.lock()
	if err != nil {
		return Result{}, fmt.Errorf("lock %s: %w", g.LockFile(), err)
	}
	defer unlock()
	// the kernel flags a dump during which something changed (zebra-rs installs
	// routes and next hops all the time); everything here can simply be repeated
	for i := 0; ; i++ {
		res, err := g.reconcile()
		if i == 4 || !errors.Is(err, netlink.ErrDumpInterrupted) {
			return res, err
		}
	}
}

func (g *Gateway) reconcile() (Result, error) {
	desired, res, err := g.Plan()
	if err != nil {
		return res, err
	}
	if !g.SkipKernel {
		if err := EnsureKernel(g.Config, res.Identity); err != nil {
			return res, fmt.Errorf("kernel: %w", err)
		}
	}
	if len(res.Removed) > 0 {
		g.Log.Info("removing stale configuration", "commands", strings.Join(res.Removed, "; "))
	}
	for _, l := range res.Missing {
		g.Log.Info("drift", "line", l)
	}
	changed := len(res.Removed)+len(res.Missing) > 0
	if changed {
		if err := g.Zebra.Apply(slices.Concat(res.Removed, zebra.Pruned(res.Removed, desired), res.Missing)); err != nil {
			return res, fmt.Errorf("apply: %w", err)
		}
		res.Applied = len(res.Missing) > 0
	}
	if !g.SkipKernel {
		vrfs, err := removeStaleL3VNIs(g.Config, res.Identity)
		if err != nil {
			return res, fmt.Errorf("kernel: %w", err)
		}
		for _, vrf := range vrfs {
			g.Log.Info("removed provisioned vrf", "vrf", vrf)
		}
	}
	if changed {
		if err := g.saveState(desired); err != nil {
			return res, err
		}
		// verify: every desired line must be in the running configuration now
		running, err := g.Zebra.Running()
		if err != nil {
			return res, fmt.Errorf("read running-config: %w", err)
		}
		if m := zebra.Missing(desired, running); len(m) > 0 {
			return res, fmt.Errorf("%d line(s) still missing after apply, e.g. %q", len(m), m[0])
		}
	} else if _, err := os.Stat(g.StateFile); errors.Is(err, os.ErrNotExist) {
		if err := g.saveState(desired); err != nil {
			return res, err
		}
	}
	return res, nil
}

// Run reconciles until ctx is done. Errors are logged and retried, which also
// covers zebra-rs not being up yet and the base system reloading its config.
// Between reconciles it checks readiness every readyPoll. A change that holds
// for readyDebounceN polls triggers a reconcile at once: the locator is
// withdrawn when the EVPN sessions go down and announced again once they have
// converged. The debounce keeps a transient reading from flapping the locator.
func (g *Gateway) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	poll := time.NewTicker(readyPoll)
	defer poll.Stop()
	healthTick := time.NewTicker(healthPoll)
	defer healthTick.Stop()
	defer func() { g.withdrawn = nil }()
	g.markWithdrawn(nil) // a marker from an earlier run is stale
	bad, good := 0, 0
	var debounce readyDebounce
	initial := g.readiness()
	g.gate = &initial
	defer func() { g.gate = nil }()
	g.Monitor.update(func(s *Snapshot) { s.Interval = interval })
	for {
		g.takeAPI()
		res, err := g.Reconcile()
		switch {
		case err != nil:
			g.Log.Error("reconcile", "err", err)
		case res.Applied || len(res.Removed) > 0:
			g.Log.Info("reconciled", "asn", res.Identity.ASN, "routerID", res.Identity.RouterID, "applied", res.Applied, "missingLines", len(res.Missing))
		default:
			g.Log.Debug("in sync")
		}
		state, reason := LocatorAnnounced, ""
		if err == nil {
			switch {
			case res.Drained:
				state = LocatorDrained
			case res.Withdrawn.Reason != "":
				state, reason = LocatorWithdrawn, res.Withdrawn.Reason
			case !res.Readiness.Ready:
				state, reason = LocatorWithheld, res.Readiness.Reason
			}
			if state != g.lastLogged {
				g.lastLogged = state
				g.Log.Info("locator "+state, "reason", reason)
			}
		}
		g.observe(res, err, state, reason)
	wait:
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				break wait
			case <-g.wake:
				break wait
			case <-healthTick.C:
				if g.routerID == "" {
					continue
				}
				h := g.checkHealth(g.routerID, false)
				if h.OK {
					bad, good = 0, good+1
				} else {
					bad, good = bad+1, 0
				}
				switch {
				case g.withdrawn == nil && bad >= healthDown:
					g.withdrawn = &h
					g.markWithdrawn(&h)
					g.Monitor.update(func(s *Snapshot) { s.Withdrawals++ })
					break wait
				case g.withdrawn != nil && good >= healthUp:
					g.withdrawn = nil
					g.markWithdrawn(nil)
					break wait
				case g.withdrawn != nil && !h.OK:
					g.withdrawn = &h // keep the reason current
				}
				// a new leaf (route target) or the first or last host of an
				// aggregate: don't wait for the interval
				if !g.readFabric().equal(g.fabric) {
					break wait
				}
			case <-poll.C:
				r := g.readiness()
				if debounce.flip(r.Ready, g.gate.Ready) {
					g.gate = &r
					break wait
				}
			}
		}
	}
}

// identity checks what the running configuration says about the base setup
// against the config and the requirements.
func (g *Gateway) identity(base zebra.Base) (zebra.Identity, error) {
	id := base.Identity
	gw := g.Config.Gateway
	if gw.ASN != 0 && gw.ASN != id.ASN {
		return id, fmt.Errorf("gateway.asn %d does not match the running BGP instance (AS %d)", gw.ASN, id.ASN)
	}
	if gw.RouterID != "" {
		if id.RouterID != "" && gw.RouterID != id.RouterID {
			return id, fmt.Errorf("gateway.routerID %s does not match the running BGP router-id %s", gw.RouterID, id.RouterID)
		}
		id.RouterID = gw.RouterID
	}
	if id.RouterID == "" {
		return id, fmt.Errorf("the BGP instance has no explicit router-id; set gateway.routerID")
	}
	if tv := g.Config.Transport.VRF; tv != "" {
		if !base.VRFInstances[tv] {
			return id, fmt.Errorf("no BGP instance for the transport vrf %s (router bgp vrf %s) in the running configuration", tv, tv)
		}
		if len(id.TransportRTs) == 0 {
			return id, fmt.Errorf("the transport vrf %s has no EVPN export route target (vrf %s evpn route-target export)", tv, tv)
		}
	}
	if !base.AdvertiseAllVNI {
		return id, fmt.Errorf("the provisioned L3VNIs need \"advertise-all-vni true\" in the BGP instance's evpn address family")
	}
	if len(id.FabricGroups) == 0 {
		return id, fmt.Errorf("no interface-neighbor in a neighbor-group with the evpn address family: open-dci filters the sessions into the fabric through their group")
	}
	for _, p := range g.Config.Peers {
		if p.Interface != "" && !slices.Contains(id.FabricGroups, id.Interfaces[p.Interface]) {
			return id, fmt.Errorf("peer %s: no interface-neighbor in a neighbor-group with the evpn address family in the running configuration", p.Interface)
		}
	}
	return id, nil
}

func (g *Gateway) saveState(desired []string) error {
	if g.StateFile == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(g.StateFile), 0o755); err != nil {
		return err
	}
	return os.WriteFile(g.StateFile, []byte(strings.Join(desired, "\n")+"\n"), 0o644)
}
