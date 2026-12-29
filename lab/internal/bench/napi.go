package bench

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// pollVeth makes a veth end receive like a NIC queue: from a ring of its own,
// polled by a NAPI thread pinned to cpu. By default a veth hands packets to
// the receiving CPU's backlog, one queue shared by everything on that CPU: a
// flood would push out the gateway's own packets on their way through its
// other veths, which doesn't happen behind a NIC.
//
// The interface must be in the namespaces of the calling thread.
func pollVeth(dev string, cpu int) error {
	// GRO switches a veth's receive side to NAPI, but only for packets from a
	// peer without TSO; this end is the other one's peer
	if err := ethtoolSet(dev, unix.ETHTOOL_STSO, 0); err != nil {
		return fmt.Errorf("%s: TSO off: %w", dev, err)
	}
	if err := ethtoolSet(dev, unix.ETHTOOL_SGRO, 1); err != nil {
		return fmt.Errorf("%s: GRO on: %w", dev, err)
	}
	before := napiThreads(dev)
	if err := os.WriteFile("/sys/class/net/"+dev+"/threaded", []byte("1"), 0o644); err != nil {
		return fmt.Errorf("%s: threaded NAPI: %w", dev, err)
	}
	var set unix.CPUSet
	set.Set(cpu)
	for range 50 {
		pinned := 0
		for pid := range napiThreads(dev) {
			if before[pid] {
				continue
			}
			if err := unix.SchedSetaffinity(pid, &set); err != nil {
				return fmt.Errorf("%s: pin NAPI thread: %w", dev, err)
			}
			pinned++
		}
		if pinned > 0 {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return fmt.Errorf("%s: its NAPI thread isn't visible (in a container: run it with --pid=host)", dev)
}

// napiThreads finds the kernel threads "napi/<dev>-<id>" (the name is cut to
// 15 characters).
func napiThreads(dev string) map[int]bool {
	name := "napi/" + dev + "-"
	if len(name) > 15 {
		name = name[:15]
	}
	out := map[int]bool{}
	files, _ := filepath.Glob("/proc/[0-9]*/comm")
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil || !strings.HasPrefix(string(b), name) {
			continue
		}
		if pid, err := strconv.Atoi(filepath.Base(filepath.Dir(f))); err == nil {
			out[pid] = true
		}
	}
	return out
}
