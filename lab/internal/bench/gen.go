package bench

import (
	"errors"
	"fmt"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

const batch = 64 // frames per sendmmsg

// Generator sends frames on an interface as fast as asked for (or as it can),
// from several threads through AF_PACKET sockets that bypass the qdisc.
type Generator struct {
	dev  netlink.Link
	cpus []int // one thread each
	sent atomic.Uint64
	errs atomic.Pointer[error]
	// full: a send the interface rejects counts as offered. The queue behind a
	// veth is the DUT's own receive queue, so a full one is the DUT's loss;
	// a NIC rejects packets because the NIC or the wire is the limit.
	full bool
}

// NewGenerator prepares dev: up, with an MTU for full-size packets, and
// dropping what it receives as early as possible (the DUT's output only has
// to leave the DUT). Close undoes the latter.
func NewGenerator(dev string, mtu int, cpus []int) (*Generator, error) {
	l, err := netlink.LinkByName(dev)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dev, err)
	}
	if err := refuseUsed(l); err != nil {
		return nil, err
	}
	if len(cpus) == 0 {
		return nil, errors.New("no CPUs for the generator")
	}
	if err := netlink.LinkSetMTU(l, mtu); err != nil {
		return nil, fmt.Errorf("%s: mtu %d: %w", dev, mtu, err)
	}
	if err := netlink.LinkSetUp(l); err != nil {
		return nil, err
	}
	g := &Generator{dev: l, cpus: cpus}
	if err := netlink.QdiscAdd(g.clsact()); err != nil {
		return nil, fmt.Errorf("%s: clsact (in use by something else?): %w", dev, err)
	}
	drop := &netlink.GenericAction{ActionAttrs: netlink.ActionAttrs{Action: netlink.TC_ACT_SHOT}}
	if err := netlink.FilterAdd(&netlink.MatchAll{
		FilterAttrs: netlink.FilterAttrs{LinkIndex: l.Attrs().Index, Parent: netlink.HANDLE_MIN_INGRESS, Priority: 1, Protocol: unix.ETH_P_ALL},
		Actions:     []netlink.Action{drop},
	}); err != nil {
		g.Close()
		return nil, fmt.Errorf("%s: drop filter: %w", dev, err)
	}
	return g, nil
}

func (g *Generator) clsact() netlink.Qdisc {
	return &netlink.Clsact{QdiscAttrs: netlink.QdiscAttrs{
		LinkIndex: g.dev.Attrs().Index, Handle: netlink.MakeHandle(0xffff, 0), Parent: netlink.HANDLE_CLSACT,
	}}
}

// PollOn polls the interface, a veth, on cpu: the DUT's CPU then only pays
// for handing over its output, as with a NIC.
func (g *Generator) PollOn(cpu int) error {
	g.full = true
	return pollVeth(g.dev.Attrs().Name, cpu)
}

// Close removes the drop filter.
func (g *Generator) Close() error { return netlink.QdiscDel(g.clsact()) }

// MAC is the interface's address.
func (g *Generator) MAC() net.HardwareAddr { return g.dev.Attrs().HardwareAddr }

func htons(v uint16) uint16 { return v<<8 | v>>8 }

func (g *Generator) socket(proto uint16) (int, error) {
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, int(htons(proto)))
	if err != nil {
		return -1, fmt.Errorf("packet socket (needs root): %w", err)
	}
	if err := unix.Bind(fd, &unix.SockaddrLinklayer{Protocol: htons(proto), Ifindex: g.dev.Attrs().Index}); err != nil {
		unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

type mmsghdr struct {
	hdr unix.Msghdr
	n   uint32
	_   [4]byte
}

// Start sends frames in turn at pps packets per second (0: as fast as
// possible) until the returned function is called.
func (g *Generator) Start(frames [][]byte, pps float64) (stop func() error) {
	g.sent.Store(0)
	g.errs.Store(nil)
	var quit atomic.Bool
	var wg sync.WaitGroup
	for i, cpu := range g.cpus {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runtime.LockOSThread() // pinned: not returned to the pool
			var set unix.CPUSet
			set.Set(cpu)
			err := unix.SchedSetaffinity(0, &set)
			if err == nil {
				// every thread starts elsewhere in the list
				err = g.send(frames, i*len(frames)/len(g.cpus), pps/float64(len(g.cpus)), &quit)
			}
			if err != nil {
				g.errs.Store(&err)
			}
		}()
	}
	return func() error {
		quit.Store(true)
		wg.Wait()
		if e := g.errs.Load(); e != nil {
			return *e
		}
		return nil
	}
}

func (g *Generator) send(frames [][]byte, first int, pps float64, quit *atomic.Bool) error {
	fd, err := g.socket(0) // protocol 0: receives nothing
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := unix.SetsockoptInt(fd, unix.SOL_PACKET, unix.PACKET_QDISC_BYPASS, 1); err != nil {
		return err
	}
	unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_SNDBUFFORCE, 16<<20)

	// headers for the whole list, plus a batch from its start for the wrap-around
	n := len(frames)
	iovs, msgs := make([]unix.Iovec, n+batch), make([]mmsghdr, n+batch)
	for i := range msgs {
		f := frames[i%n]
		iovs[i].Base = &f[0]
		iovs[i].SetLen(len(f))
		msgs[i].hdr.Iov = &iovs[i]
		msgs[i].hdr.SetIovlen(1)
	}
	start, pos := time.Now(), first%n
	var sent uint64
	for !quit.Load() {
		if pps > 0 {
			// behind by more than 10 ms: don't catch up with a burst
			due := uint64(time.Since(start).Seconds() * pps)
			if sent+batch > due {
				continue
			}
			if behind := due - sent; float64(behind) > pps/100+2*batch {
				sent = due - batch
			}
		}
		r, _, errno := unix.Syscall6(unix.SYS_SENDMMSG, uintptr(fd), uintptr(unsafe.Pointer(&msgs[pos])), batch, 0, 0, 0)
		switch errno {
		case 0:
			sent += uint64(r)
			pos = (pos + int(r)) % n
			g.sent.Add(uint64(r))
		case unix.ENOBUFS: // the interface's queue is full
			if g.full {
				sent++
				pos = (pos + 1) % n
				g.sent.Add(1)
			}
		case unix.EAGAIN, unix.EINTR:
		default:
			return fmt.Errorf("send: %w", errno)
		}
	}
	runtime.KeepAlive(frames)
	runtime.KeepAlive(iovs)
	return nil
}

// Verify sends each frame alone and checks that it comes back forwarded
// correctly. It returns the bytes the SRv6 encapsulation takes on the wire
// (0 if none of the frames was encapsulated).
func (g *Generator) Verify(frames [][]byte, mode Mode) (srv6Bytes int, err error) {
	fd, err := g.socket(unix.ETH_P_ALL)
	if err != nil {
		return 0, err
	}
	defer unix.Close(fd)
	if err := unix.SetsockoptInt(fd, unix.SOL_PACKET, unix.PACKET_IGNORE_OUTGOING, 1); err != nil {
		return 0, err
	}
	tv := unix.NsecToTimeval((100 * time.Millisecond).Nanoseconds())
	if err := unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv); err != nil {
		return 0, err
	}
	buf := make([]byte, 65536)
	for _, f := range frames {
		in, err := Parse(f)
		if err != nil {
			return 0, err
		}
		if _, err := unix.Write(fd, f); err != nil {
			return 0, fmt.Errorf("send: %w", err)
		}
		last := errors.New("nothing came back")
		ok := false
		for end := time.Now().Add(2 * time.Second); !ok && time.Now().Before(end); {
			n, err := unix.Read(fd, buf)
			if err != nil {
				if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EINTR) {
					continue
				}
				return 0, err
			}
			out, err := Parse(buf[:n])
			if err != nil {
				continue // e.g. the DUT's neighbour discovery
			}
			if last = Forwarded(in, out, mode); last == nil {
				ok = true
				srv6Bytes = max(srv6Bytes, out.SRv6Bytes)
			}
		}
		if !ok {
			return 0, fmt.Errorf("the DUT doesn't forward %s → %s (VNIs %v, SID %v): %w", in.Src, in.Dst, in.VNIs, in.SRv6Dst, last)
		}
	}
	return srv6Bytes, nil
}
