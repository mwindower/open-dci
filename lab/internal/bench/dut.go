package bench

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"

	"github.com/mwindower/open-dci/internal/gateway"
	"github.com/mwindower/open-dci/internal/zebra"
	"github.com/mwindower/open-dci/lab/internal/node"
)

// DUTOptions configure the device under test.
type DUTOptions struct {
	Mode    Mode
	Dev     string // the uplink; it moves into the DUT's own network namespace
	PeerMAC string // the generator's MAC
	Tenants int
	MTU     int
	Routes  RouteStyle
	Paths   int   // next hops towards the exits (ECMP), all on Dev
	RPSCPUs []int // spread received packets over these CPUs in software
	PollCPU int   // the uplink is a veth: poll it on this CPU (-1: it is a NIC)
}

// DUT is a running device under test. Its network namespace, and with it
// everything it configured, disappears with the process; a physical uplink
// returns to the initial namespace (down, without its former addresses).
type DUT struct {
	Info Info
	h    *netlink.Handle
	dev  string
}

// StartDUT builds the gateway in a new network namespace.
func StartDUT(o DUTOptions) (*DUT, error) {
	type result struct {
		d   *DUT
		err error
	}
	c := make(chan result)
	go func() {
		// the thread stays in the new namespaces, so it must not be reused
		runtime.LockOSThread()
		d, err := startDUT(o)
		c <- result{d, err}
		if err == nil {
			select {}
		}
	}()
	r := <-c
	return r.d, r.err
}

func startDUT(o DUTOptions) (*DUT, error) {
	cfg, err := gatewayConfig(o.Mode, o.Tenants, o.Dev)
	if err != nil {
		return nil, err
	}
	link, err := netlink.LinkByName(o.Dev)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", o.Dev, err)
	}
	if err := refuseUsed(link); err != nil {
		return nil, err
	}
	info := Info{Mode: o.Mode, MAC: link.Attrs().HardwareAddr.String(), Kernel: kernelRelease(), CPU: cpuModel(), Driver: driver(o.Dev)}

	orig, err := netlink.NewHandle(unix.NETLINK_ROUTE)
	if err != nil {
		return nil, err
	}
	defer orig.Close()
	// the mount namespace is for /sys, which shows the interfaces of the
	// network namespace it was mounted in
	if err := unix.Unshare(unix.CLONE_NEWNET | unix.CLONE_NEWNS); err != nil {
		return nil, fmt.Errorf("new network namespace (needs root): %w", err)
	}
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		return nil, fmt.Errorf("private mounts: %w", err)
	}
	if err := unix.Mount("sysfs", "/sys", "sysfs", 0, ""); err != nil {
		return nil, fmt.Errorf("mount sysfs: %w", err)
	}
	ns, err := netns.Get()
	if err != nil {
		return nil, err
	}
	if err := orig.LinkSetNsFd(link, int(ns)); err != nil {
		return nil, fmt.Errorf("move %s into the namespace: %w", o.Dev, err)
	}

	id := zebra.Identity{ASN: 4200000016, RouterID: dutVTEP}
	if err := node.Apply(baseConfig(o), slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		return nil, fmt.Errorf("base config: %w", err)
	}
	if err := gateway.EnsureKernel(cfg, id); err != nil {
		return nil, fmt.Errorf("gateway: %w", err)
	}
	if err := staticRoutes(o); err != nil {
		return nil, fmt.Errorf("routes: %w", err)
	}
	if o.PollCPU >= 0 {
		if err := pollVeth(o.Dev, o.PollCPU); err != nil {
			return nil, err
		}
	}
	if err := setRPS(o.Dev, o.RPSCPUs); err != nil {
		return nil, err
	}
	for i := range o.Tenants {
		m, err := linkMAC(bridgeName(i))
		if err != nil {
			return nil, err
		}
		info.RMACs = append(info.RMACs, m)
	}
	if o.Mode == ModeDCI {
		if info.DCIRMAC, err = linkMAC(fmt.Sprintf("vlan%d", dciVNI)); err != nil {
			return nil, err
		}
	}
	// its socket stays in this namespace, whichever thread uses it
	h, err := netlink.NewHandle(unix.NETLINK_ROUTE)
	if err != nil {
		return nil, err
	}
	return &DUT{Info: info, h: h, dev: o.Dev}, nil
}

// refuseUsed protects against taking away an interface that is in use.
func refuseUsed(l netlink.Link) error {
	addrs, err := netlink.AddrList(l, netlink.FAMILY_ALL)
	if err != nil {
		return err
	}
	for _, a := range addrs {
		if !a.IP.IsLinkLocalUnicast() {
			return fmt.Errorf("%s has the address %s: it seems to be in use, take a dedicated port (or remove the address)", l.Attrs().Name, a.IPNet)
		}
	}
	if l.Attrs().MasterIndex != 0 {
		return fmt.Errorf("%s belongs to a bridge, bond or VRF: it seems to be in use, take a dedicated port", l.Attrs().Name)
	}
	return nil
}

// baseConfig is the operator's part of the gateway, as in the lab's node.yaml.
func baseConfig(o DUTOptions) *node.Spec {
	s := &node.Spec{
		Loopback:   []string{dutVTEP + "/32"},
		Interfaces: []node.Interface{{Name: o.Dev, MTU: o.MTU}},
	}
	if o.Mode == ModeDCI {
		s.VRFs = []node.VRF{{Name: dciVRF, Table: dciTable}}
		s.Bridge = &node.Bridge{Name: "bridge", MTU: 9000}
		s.VNIs = []node.VNI{{VNI: dciVNI, VLAN: dciVLAN, VRF: dciVRF, Local: dutVTEP, MTU: 9000}}
	}
	return s
}

// underlayNextHop is the generator as the i-th exit.
func underlayNextHop(i int) string { return fmt.Sprintf("fe80::%x", 0x99+i) }

// staticRoutes installs what the routing daemon installs on a gateway once BGP
// has converged (docs/lab-routing.md), with permanent neighbours: FRR in the
// lab as routes with their next hops, zebra-rs as nexthop objects and groups.
func staticRoutes(o DUTOptions) error {
	index := func(name string) int {
		l, err := netlink.LinkByName(name)
		if err != nil {
			return 0
		}
		return l.Attrs().Index
	}
	peer, err := net.ParseMAC(o.PeerMAC)
	if err != nil {
		return fmt.Errorf("peer MAC: %w", err)
	}
	up := index(o.Dev)
	if err := setTunsrc(localLoopback); err != nil {
		return err
	}
	for i := range o.Paths {
		if err := neigh(up, underlayNextHop(i), peer); err != nil {
			return err
		}
	}
	nh := &nextHops{style: o.Routes, dev: o.Dev, index: up, paths: o.Paths}
	if err := nh.route(0, leafVTEP+"/32", ""); err != nil {
		return err
	}
	routes := []*netlink.Route{{Dst: cidr(localLocator), Type: unix.RTN_BLACKHOLE}}
	if o.Mode == ModeDCI {
		svi, vx, br := index(fmt.Sprintf("vlan%d", dciVNI)), index(fmt.Sprintf("vni%d", dciVNI)), index("bridge")
		// the exit's EVPN type-5 route to the remote locator
		// (FRR's next hop is ::ffff:<VTEP>, which the netlink library takes for
		// IPv4; any address with the same neighbour entry costs the same)
		const exitLL = "fe80::14"
		if err := l3vniPeer(svi, vx, br, dciVLAN, exitLL, exitVTEP, exitMAC); err != nil {
			return err
		}
		remote := route(dciTable, remoteLocator, svi)
		remote.Gw, remote.Flags = net.ParseIP(exitLL), int(netlink.FLAG_ONLINK)
		own := route(dciTable, localLocator, index("dci1"))
		own.Gw = net.ParseIP(zebra.VethLL)
		block := route(0, locatorBlock, index("dci0"))
		block.Gw = net.ParseIP(zebra.VethPeerLL)
		routes = append(routes, remote, own, block)
		if err := nh.route(0, exitVTEP+"/32", ""); err != nil {
			return err
		}
	} else if err := nh.route(0, remoteLocator, ""); err != nil {
		return err
	}
	for i := range o.Tenants {
		br, table := index(bridgeName(i)), int(tenantVNI(i))
		if err := l3vniPeer(br, index(vxlanName(i)), br, 0, leafVTEP, leafVTEP, leafMAC); err != nil {
			return err
		}
		local := route(table, localNet, br)
		local.Gw, local.Flags = net.ParseIP(leafVTEP), int(netlink.FLAG_ONLINK)
		if err := nh.route(table, remoteNet, sid(remoteLocator, i).String()); err != nil {
			return err
		}
		dt46 := &netlink.SEG6LocalEncap{Action: seg6LocalEndDT46, VrfTable: table}
		dt46.Flags[nl.SEG6_LOCAL_ACTION], dt46.Flags[nl.SEG6_LOCAL_VRFTABLE] = true, true
		own := route(0, sid(localLocator, i).String()+"/128", index(vrfName(i)))
		own.Encap = dt46
		routes = append(routes, local, own)
	}
	for _, r := range routes {
		if err := netlink.RouteReplace(r); err != nil {
			return fmt.Errorf("%s: %w", r, err)
		}
	}
	return nil
}

// nextHops installs routes via the generator in the style of a routing daemon.
type nextHops struct {
	style  RouteStyle
	dev    string
	index  int
	paths  int
	lastID int
	plain  string // the nexthop object without encapsulation, shared by all its routes
}

// route adds a route via all paths, SRv6-encapsulated if segment is set.
func (n *nextHops) route(table int, dst, segment string) error {
	if n.style == RoutesFRR {
		if err := netlink.RouteReplace(n.legacy(table, dst, segment)); err != nil {
			return fmt.Errorf("%s: %w", dst, err)
		}
		return nil
	}
	id, cmds := n.plain, ""
	if segment != "" || id == "" {
		id, cmds = n.objects(segment)
		if segment == "" {
			n.plain = id
		}
	}
	family := "-4"
	if cidr(dst).IP.To4() == nil {
		family = "-6"
	}
	t := "main"
	if table != 0 {
		t = fmt.Sprint(table)
	}
	// the netlink library has no nexthop objects
	if err := ipBatch(cmds); err != nil { // a group has no address family
		return err
	}
	return ipBatch(fmt.Sprintf("route replace %s nhid %s table %s proto bgp\n", dst, id, t), family)
}

// objects returns the commands for one nexthop object per path and, with
// several, their group, and the ID a route refers to.
func (n *nextHops) objects(segment string) (id, cmds string) {
	encap := ""
	if segment != "" {
		encap = "encap seg6 mode encap segs " + segment + " "
	}
	var ids []string
	var b strings.Builder
	for i := range n.paths {
		n.lastID++
		ids = append(ids, fmt.Sprint(n.lastID))
		fmt.Fprintf(&b, "nexthop add id %d %svia %s dev %s onlink\n", n.lastID, encap, underlayNextHop(i), n.dev)
	}
	if n.paths == 1 {
		return ids[0], b.String()
	}
	n.lastID++
	fmt.Fprintf(&b, "nexthop add id %d group %s\n", n.lastID, strings.Join(ids, "/"))
	return fmt.Sprint(n.lastID), b.String()
}

func (n *nextHops) legacy(table int, dst, segment string) *netlink.Route {
	r := &netlink.Route{Table: table, Dst: cidr(dst)}
	var hops []*netlink.NexthopInfo
	for i := range n.paths {
		h := &netlink.NexthopInfo{LinkIndex: n.index}
		if gw := net.ParseIP(underlayNextHop(i)); r.Dst.IP.To4() != nil {
			h.Via = &netlink.Via{AddrFamily: netlink.FAMILY_V6, Addr: gw}
		} else {
			h.Gw = gw
		}
		if segment != "" {
			h.Encap = &netlink.SEG6Encap{Mode: nl.SEG6_IPTUN_MODE_ENCAP, Segments: []net.IP{net.ParseIP(segment)}}
		}
		hops = append(hops, h)
	}
	if h := hops[0]; n.paths == 1 {
		r.LinkIndex, r.Gw, r.Via, r.Encap = h.LinkIndex, h.Gw, h.Via, h.Encap
	} else {
		r.MultiPath = hops
	}
	return r
}

// ipBatch runs iproute2 in the current network namespace.
func ipBatch(cmds string, options ...string) error {
	c := exec.Command("ip", append(options, "-batch", "-")...)
	c.Stdin = strings.NewReader(cmds)
	if out, err := c.CombinedOutput(); err != nil {
		return fmt.Errorf("ip: %w: %s\n%s", err, out, cmds)
	}
	return nil
}

const seg6LocalEndDT46 = 16 // SEG6_LOCAL_ACTION_END_DT46, missing in the netlink library

func cidr(s string) *net.IPNet {
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		panic(err)
	}
	return n
}

func route(table int, dst string, dev int) *netlink.Route {
	return &netlink.Route{Table: table, Dst: cidr(dst), LinkIndex: dev}
}

func neigh(dev int, ip string, m net.HardwareAddr) error {
	n := &netlink.Neigh{LinkIndex: dev, IP: net.ParseIP(ip), HardwareAddr: m, State: netlink.NUD_PERMANENT, Family: netlink.FAMILY_V6}
	if strings.Contains(ip, ":") {
		n.IP = n.IP.To16()
	} else {
		n.Family = netlink.FAMILY_V4
	}
	if err := netlink.NeighSet(n); err != nil {
		return fmt.Errorf("neighbour %s: %w", ip, err)
	}
	return nil
}

// l3vniPeer adds what zebra installs for a remote router of an L3VNI: its
// neighbour entry on the SVI, its router MAC on the bridge and in the VXLAN FDB.
func l3vniPeer(svi, vx, br, vlan int, nexthop, vtep string, m mac) error {
	hw := net.HardwareAddr(m[:])
	if err := neigh(svi, nexthop, hw); err != nil {
		return err
	}
	for _, n := range []*netlink.Neigh{
		{LinkIndex: vx, Family: unix.AF_BRIDGE, Flags: netlink.NTF_MASTER, State: netlink.NUD_NOARP, HardwareAddr: hw, Vlan: vlan, MasterIndex: br},
		{LinkIndex: vx, Family: unix.AF_BRIDGE, Flags: netlink.NTF_SELF, State: netlink.NUD_PERMANENT, HardwareAddr: hw, IP: net.ParseIP(vtep).To4()},
	} {
		if err := netlink.NeighSet(n); err != nil {
			return fmt.Errorf("fdb %s: %w", m, err)
		}
	}
	return nil
}

// setTunsrc sets the SRv6 encapsulation's source address ("ip sr tunsrc set"),
// FRR's "encapsulation source-address". Without it the kernel selects a source
// address for every packet.
func setTunsrc(addr string) error {
	const cmdSetTunsrc, attrDst = 3, 1 // linux/seg6_genl.h
	f, err := netlink.GenlFamilyGet("SEG6")
	if err != nil {
		return fmt.Errorf("SEG6 (kernel without CONFIG_IPV6_SEG6_LWTUNNEL?): %w", err)
	}
	req := nl.NewNetlinkRequest(int(f.ID), unix.NLM_F_ACK)
	req.AddData(&nl.Genlmsg{Command: cmdSetTunsrc, Version: 1})
	req.AddData(nl.NewRtAttr(attrDst, net.ParseIP(addr).To16()))
	if _, err := req.Execute(unix.NETLINK_GENERIC, 0); err != nil {
		return fmt.Errorf("SRv6 source address: %w", err)
	}
	return nil
}

func linkMAC(name string) (string, error) {
	l, err := netlink.LinkByName(name)
	if err != nil {
		return "", fmt.Errorf("%s: %w", name, err)
	}
	return l.Attrs().HardwareAddr.String(), nil
}

// setRPS lets the kernel spread the packets of every receive queue over cpus.
func setRPS(dev string, cpus []int) error {
	if len(cpus) == 0 {
		return nil
	}
	queues, err := filepath.Glob("/sys/class/net/" + dev + "/queues/rx-*/rps_cpus")
	if err != nil || len(queues) == 0 {
		return fmt.Errorf("%s: no receive queues in /sys", dev)
	}
	for _, q := range queues {
		if err := os.WriteFile(q, []byte(cpuMask(cpus)), 0o644); err != nil {
			return fmt.Errorf("RPS: %w", err)
		}
	}
	return nil
}

func kernelRelease() string {
	b, _ := os.ReadFile("/proc/sys/kernel/osrelease")
	return strings.TrimSpace(string(b))
}

func cpuModel() string {
	b, _ := os.ReadFile("/proc/cpuinfo")
	for l := range strings.Lines(string(b)) {
		if k, v, ok := strings.Cut(l, ":"); ok && strings.TrimSpace(k) == "model name" {
			return strings.TrimSpace(v)
		}
	}
	return "unknown"
}

func driver(dev string) string {
	p, err := os.Readlink("/sys/class/net/" + dev + "/device/driver")
	if errors.Is(err, syscall.ENOENT) {
		return "virtual"
	}
	return filepath.Base(p)
}
