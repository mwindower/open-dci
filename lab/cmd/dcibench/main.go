// dcibench measures how many packets per second a gateway's kernel data path
// forwards (docs/throughput.md):
//
//	dcibench dut   -dev eth1 -peer-mac <MAC>   on the server under test
//	dcibench gen   -dev eth1 -dut <host:port>  on the generator, wired to it
//	dcibench local                             both on this machine, over a veth
//
// It needs root. Everything the DUT configures lives in its own network
// namespace and disappears with the process.
package main

import (
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/vishvananda/netlink"

	"github.com/mwindower/open-dci/lab/internal/bench"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch cmd, args := os.Args[1], os.Args[2:]; cmd {
	case "dut":
		err = dut(args)
	case "gen":
		err = gen(args)
	case "local":
		err = local(args)
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "dcibench:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: dcibench dut|gen|local [flags]   (-h lists them)")
	os.Exit(2)
}

type dutFlags struct {
	mode, rps, routes   *string
	tenants, mtu, paths *int
}

func addDUTFlags(fs *flag.FlagSet) dutFlags {
	return dutFlags{
		mode:    fs.String("mode", "default", "transport mode: default (default VRF) or dci (DCI network)"),
		rps:     fs.String("rps-cpus", "", "spread received packets over these CPUs in software (RPS), e.g. 2-15"),
		tenants: fs.Int("vrfs", 16, "tenant VRFs to provision"),
		mtu:     fs.Int("mtu", 9216, "MTU of the port"),
		routes:  fs.String("routes", "zebra-rs", "install routes like zebra-rs (nexthop objects) or frr (next hops in the routes)"),
		paths:   fs.Int("paths", 2, "next hops towards the exits (ECMP), all on the one port"),
	}
}

func dut(args []string) error {
	fs := flag.NewFlagSet("dut", flag.ExitOnError)
	f := addDUTFlags(fs)
	dev := fs.String("dev", "", "port wired to the generator (moves into a network namespace of its own)")
	peer := fs.String("peer-mac", "", "MAC of the generator's port")
	listen := fs.String("listen", "127.0.0.1:9480", "address serving the counters to the generator (no authentication, read-only)")
	fs.Parse(args)
	if *dev == "" || *peer == "" {
		return fmt.Errorf("dut: -dev and -peer-mac are required")
	}
	o, err := f.options(*dev, *peer)
	if err != nil {
		return err
	}
	d, err := bench.StartDUT(o)
	if err != nil {
		return err
	}
	fmt.Printf("%s mode, %d tenant VRFs on %s (%s, %s), %s, kernel %s; counters on %s; Ctrl-C ends it\n",
		o.Mode, o.Tenants, *dev, d.Info.Driver, d.Info.MAC, d.Info.CPU, d.Info.Kernel, *listen)
	return http.ListenAndServe(*listen, d.Handler())
}

func (f dutFlags) options(dev, peer string) (o bench.DUTOptions, err error) {
	o = bench.DUTOptions{Dev: dev, PeerMAC: peer, Tenants: *f.tenants, MTU: *f.mtu, Paths: *f.paths, PollCPU: -1}
	if o.Paths < 1 || o.Paths > 64 {
		return o, fmt.Errorf("paths: %d, want 1 to 64", o.Paths)
	}
	if o.Routes, err = bench.ParseRouteStyle(*f.routes); err != nil {
		return o, err
	}
	if o.Mode, err = bench.ParseMode(*f.mode); err != nil {
		return o, err
	}
	o.RPSCPUs, err = bench.ParseCPUs(*f.rps)
	return o, err
}

type genFlags struct {
	dirs, sizes, tenants, flows, labels, cpus, csv *string
	duration                                       *time.Duration
	loss                                           *float64
}

func addGenFlags(fs *flag.FlagSet) genFlags {
	return genFlags{
		dirs:     fs.String("dir", "encap,decap,both", "directions: encap (VXLAN → SRv6), decap (SRv6 → VXLAN), both"),
		sizes:    fs.String("size", "64,1400", "tenant packet sizes in bytes (IPv4)"),
		tenants:  fs.String("tenants", "1,16", "tenants with traffic"),
		flows:    fs.String("flows", "1024", "flows per tenant and direction"),
		labels:   fs.String("flow-label", "true", "SRv6 flow label from the inner flow, as open-dci sets it: true, false, or both (true,false)"),
		cpus:     fs.String("cpus", "", "CPUs that send, one thread each (default: all but the first)"),
		csv:      fs.String("csv", "", "also write the results to this file"),
		duration: fs.Duration("duration", 10*time.Second, "length of one measurement"),
		loss:     fs.Float64("loss", 0, "also search the highest rate that loses at most this percentage, e.g. 0.1 (up to ten measurements more per line)"),
	}
}

func gen(args []string) error {
	fs := flag.NewFlagSet("gen", flag.ExitOnError)
	f := addGenFlags(fs)
	dev := fs.String("dev", "", "port wired to the DUT; everything it receives is dropped meanwhile")
	addr := fs.String("dut", "", "host:port of the DUT's counters (dut -listen)")
	mtu := fs.Int("mtu", 9216, "MTU of the port")
	fs.Parse(args)
	if *dev == "" || *addr == "" {
		return fmt.Errorf("gen: -dev and -dut are required")
	}
	c, info, err := bench.NewClient(*addr)
	if err != nil {
		return err
	}
	return f.run(*dev, *mtu, c, info, nil, -1)
}

func local(args []string) error {
	fs := flag.NewFlagSet("local", flag.ExitOnError)
	d, f := addDUTFlags(fs), addGenFlags(fs)
	n := runtime.NumCPU()
	dutCPU := fs.Int("dut-cpu", n-1, "CPU that forwards (best one whose SMT sibling is idle)")
	fs.Parse(args)
	dutCPUs := []int{*dutCPU}
	rps, err := bench.ParseCPUs(*d.rps)
	if err != nil {
		return err
	}
	for _, c := range rps {
		if c != *dutCPU {
			dutCPUs = append(dutCPUs, c)
		}
	}
	// CPU 0 polls the DUT's output; several senders per forwarding CPU, to saturate it
	const sinkCPU = 0
	if *f.cpus == "" {
		taken := map[int]bool{sinkCPU: true}
		for _, c := range dutCPUs {
			taken[c] = true
		}
		var cpus []string
		for i := range n {
			if !taken[i] && len(cpus) < 6*len(dutCPUs) {
				cpus = append(cpus, strconv.Itoa(i))
			}
		}
		*f.cpus = strings.Join(cpus, ",")
	}
	const here, there = "dcibench0", "dcibench1"
	veth := &netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: here}, PeerName: there}
	if err := netlink.LinkAdd(veth); err != nil {
		return fmt.Errorf("veth (needs root): %w", err)
	}
	defer netlink.LinkDel(veth)
	l, err := netlink.LinkByName(here)
	if err != nil {
		return err
	}
	// the DUT's nexthop objects need a carrier, so this end comes up first
	if err := netlink.LinkSetUp(l); err != nil {
		return err
	}
	o, err := d.options(there, l.Attrs().HardwareAddr.String())
	if err != nil {
		return err
	}
	o.PollCPU = *dutCPU
	dut, err := bench.StartDUT(o)
	if err != nil {
		return err
	}
	return f.run(here, *d.mtu, dut, &dut.Info, dutCPUs, sinkCPU)
}

// run measures every combination of the flags. sinkCPU polls dev if it is the
// local veth (-1: it is a NIC).
func (f genFlags) run(dev string, mtu int, src bench.Source, info *bench.Info, dutCPUs []int, sinkCPU int) error {
	traffic, err := f.traffic()
	if err != nil {
		return err
	}
	cpus, err := bench.ParseCPUs(*f.cpus)
	if err != nil {
		return err
	}
	if len(cpus) == 0 {
		for i := 1; i < runtime.NumCPU(); i++ {
			cpus = append(cpus, i)
		}
	}
	g, err := bench.NewGenerator(dev, mtu, cpus)
	if err != nil {
		return err
	}
	defer g.Close()
	if sinkCPU >= 0 {
		if err := g.PollOn(sinkCPU); err != nil {
			return err
		}
	}
	interrupted := make(chan os.Signal, 1)
	signal.Notify(interrupted, os.Interrupt, syscall.SIGTERM)

	b := &bench.Bench{Gen: g, DUT: src, Info: info, Warmup: time.Second, Duration: *f.duration, DUTCPUs: dutCPUs}
	fmt.Printf("DUT: %s mode, %d tenant VRFs, %s, NIC driver %s, kernel %s\n", info.Mode, len(info.RMACs), info.CPU, info.Driver, info.Kernel)

	// before measuring anything: does the DUT forward correctly?
	probe := bench.Traffic{Dir: bench.Both, Size: 1400, Tenants: len(info.RMACs), Flows: 1, FlowLabel: true}
	frames, err := bench.Frames(probe, info, g.MAC())
	if err != nil {
		return err
	}
	overhead, err := g.Verify(frames, info.Mode)
	if err != nil {
		return err
	}
	fmt.Printf("verified: all tenants forwarded in both directions; SRv6 takes %d B per packet\n\n", overhead)

	var results []*bench.Result
	for _, t := range traffic {
		select {
		case <-interrupted:
			fmt.Fprintln(os.Stderr, "interrupted, results so far:")
			return f.report(results)
		default:
		}
		r, err := b.Run(t, 0)
		if err != nil {
			return err
		}
		results = append(results, r)
		if *f.loss > 0 {
			if r, err = b.Search(t, r, *f.loss/100); err != nil {
				return err
			}
			results = append(results, r)
		}
		fmt.Fprintf(os.Stderr, "%s, %d B, %d tenants, %d flows: %.3f Mpps\n", t.Dir, t.Size, t.Tenants, t.Flows, r.Forwarded/1e6)
	}
	fmt.Fprintln(os.Stderr)
	return f.report(results)
}

func (f genFlags) report(rs []*bench.Result) error {
	if *f.csv != "" {
		w, err := os.Create(*f.csv)
		if err != nil {
			return err
		}
		if err := bench.WriteCSV(w, rs); err != nil {
			return err
		}
		if err := w.Close(); err != nil {
			return err
		}
	}
	return bench.WriteTable(os.Stdout, rs)
}

func (f genFlags) traffic() ([]bench.Traffic, error) {
	ints := func(s string) (out []int, err error) {
		for _, p := range strings.Split(s, ",") {
			n, err := strconv.Atoi(strings.TrimSpace(p))
			if err != nil {
				return nil, err
			}
			out = append(out, n)
		}
		return out, nil
	}
	sizes, err := ints(*f.sizes)
	if err != nil {
		return nil, fmt.Errorf("-size: %w", err)
	}
	tenants, err := ints(*f.tenants)
	if err != nil {
		return nil, fmt.Errorf("-tenants: %w", err)
	}
	flows, err := ints(*f.flows)
	if err != nil {
		return nil, fmt.Errorf("-flows: %w", err)
	}
	var out []bench.Traffic
	for _, dir := range strings.Split(*f.dirs, ",") {
		d, err := bench.ParseDirection(dir)
		if err != nil {
			return nil, err
		}
		for _, l := range strings.Split(*f.labels, ",") {
			label, err := strconv.ParseBool(l)
			if err != nil {
				return nil, fmt.Errorf("-flow-label: %w", err)
			}
			for _, s := range sizes {
				for _, n := range tenants {
					for _, fl := range flows {
						out = append(out, bench.Traffic{Dir: d, Size: s, Tenants: n, Flows: fl, FlowLabel: label})
					}
				}
			}
		}
	}
	return out, nil
}
