package gateway

import (
	"fmt"
	"os"
	"slices"

	"github.com/vishvananda/netlink"

	"github.com/mwindower/open-dci/internal/config"
	"github.com/mwindower/open-dci/internal/kernel"
	"github.com/mwindower/open-dci/internal/zebra"
)

// screen sets aside the API networks that can't be provisioned on this
// gateway because the kernel or zebra-rs already use their names, VNI or table
// for something open-dci didn't create (e.g. a VRF of the base config).
// Provisioning one of them would fail the whole reconcile, every round, and
// leave all other networks unreconciled: one bad write through the API
// would freeze the gateway. The networks of the config file aren't
// screened: a conflict there is the operator's error and stops the
// reconcile loudly.
//
// Plan screens the wanted config (unscreened) every round, so a network
// applies once its conflict is gone; Config is the screened config until
// takeAPI adopts a new one. Must run on Run's goroutine (or a command's).
func (g *Gateway) screen(base zebra.Base) {
	g.mu.Lock()
	defer g.mu.Unlock()
	wanted := g.Config
	if g.unscreened != nil && g.Config == g.screened {
		wanted = g.unscreened
	}
	g.Config, g.unscreened, g.screened, g.blocked = wanted, nil, nil, nil
	if g.static == nil || len(wanted.Networks) == len(g.static.Networks) {
		return
	}
	var links []netlink.Link
	if !g.SkipKernel {
		links, _ = netlink.LinkList() // without it, the kernel checks pass; the reconcile reports the error
	}
	raw, _ := os.ReadFile(g.StateFile)
	prev := map[string]bool{} // VRF instances open-dci added
	if b, _ := zebra.DiscoverBase(zebra.Parse(string(raw)), ""); b.VRFInstances != nil {
		prev = b.VRFInstances
	}
	out := *wanted
	out.Networks = nil
	for _, n := range wanted.Networks {
		if slices.ContainsFunc(g.static.Networks, func(s config.Network) bool { return s.VRF == n.VRF }) {
			out.Networks = append(out.Networks, n)
			continue
		}
		reason := kernelConflict(n, links, g.SkipKernel)
		if reason == "" {
			reason = zebraConflict(n, wanted, base, prev, links, g.SkipKernel)
		}
		if reason == "" {
			out.Networks = append(out.Networks, n)
			continue
		}
		g.blocked = append(g.blocked, config.Skipped{VRF: n.VRF, Group: n.Group, Reason: reason})
	}
	if len(g.blocked) == 0 {
		return
	}
	if !slices.Equal(g.blocked, g.lastBlocked) {
		for _, b := range g.blocked {
			g.Log.Warn("api: network not applied", "vrf", b.VRF, "group", b.Group, "reason", b.Reason)
		}
	}
	g.lastBlocked = g.blocked
	g.Config, g.unscreened, g.screened = &out, wanted, &out
}

// kernelConflict: a device open-dci would create for n exists without its
// tag, or a foreign device uses n's VNI or table.
func kernelConflict(n config.Network, links []netlink.Link, skip bool) string {
	if skip {
		return ""
	}
	names := map[string]bool{n.VRF: true, n.BridgeName(): true, n.VxlanName(): true}
	for _, l := range links {
		a := l.Attrs()
		if a.Alias == kernel.OwnerAlias {
			continue
		}
		switch {
		case names[a.Name]:
			return fmt.Sprintf("%s exists but was not created by open-dci", a.Name)
		case l.Type() == "vxlan" && uint32(l.(*netlink.Vxlan).VxlanId) == n.VNI:
			return fmt.Sprintf("VNI %d is used by %s, which open-dci didn't create", n.VNI, a.Name)
		case l.Type() == "vrf" && l.(*netlink.Vrf).Table == n.Table:
			return fmt.Sprintf("table %d is used by vrf %s, which open-dci didn't create", n.Table, a.Name)
		}
	}
	return ""
}

// zebraConflict: zebra-rs maps n's VNI to a VRF that isn't one of open-dci's,
// or has a BGP instance for n's VRF that open-dci didn't add (added).
func zebraConflict(n config.Network, cfg *config.Config, base zebra.Base, added map[string]bool, links []netlink.Link, skip bool) string {
	if vrf, ok := base.L3VNIs[n.VNI]; ok && vrf != n.VRF && !slices.ContainsFunc(cfg.Networks, func(o config.Network) bool { return o.VRF == vrf }) {
		return fmt.Sprintf("VNI %d belongs to zebra-rs vrf %s", n.VNI, vrf)
	}
	if !base.VRFInstances[n.VRF] || added[n.VRF] {
		return ""
	}
	if !skip && slices.ContainsFunc(links, func(l netlink.Link) bool {
		return l.Attrs().Name == n.VRF && l.Attrs().Alias == kernel.OwnerAlias
	}) {
		return "" // provisioned by open-dci (the state file is gone)
	}
	return fmt.Sprintf("zebra-rs has a BGP instance for vrf %s that open-dci didn't add", n.VRF)
}

// Blocked returns the API networks that the last reconcile set aside.
func (g *Gateway) Blocked() []config.Skipped {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.blocked)
}
