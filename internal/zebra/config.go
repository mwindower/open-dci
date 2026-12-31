package zebra

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Parse splits a configuration in formal form into its lines.
func Parse(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "set ") {
			out = append(out, l)
		}
	}
	return out
}

func lineSet(lines []string) map[string]bool {
	m := make(map[string]bool, len(lines))
	for _, l := range lines {
		m[l] = true
	}
	return m
}

// Missing returns the desired lines that the running configuration lacks.
func Missing(desired, running []string) []string {
	have := lineSet(running)
	var out []string
	for _, l := range desired {
		if !have[l] {
			out = append(out, l)
		}
	}
	return out
}

// Removals returns the delete commands for what open-dci applied before (prev,
// the state file) and doesn't want any more, as far as it is still there.
//
// Deleting only the leaves would leave the containers behind, and an empty one
// isn't harmless: a policy entry without match applies to every route. The
// running configuration prints a container or list entry as a line of its own,
// the common prefix of its leaves, so each stale leaf is widened to the topmost
// printed container that holds nothing but stale lines.
func Removals(prev, running, desired []string) []string {
	want, had, have := lineSet(desired), lineSet(prev), lineSet(running)
	// holders: the containers of every leaf that stays (wanted, or not
	// open-dci's), i.e. those that must not be deleted
	keep := map[string]bool{}
	parents := map[string]bool{}
	for _, l := range running {
		eachPrefix(l, func(p string) bool { parents[p] = parents[p] || have[p]; return true })
	}
	mark := func(l string) { eachPrefix(l, func(p string) bool { keep[p] = true; return true }) }
	for _, l := range running {
		if !parents[l] && !(had[l] && !want[l]) {
			mark(l)
		}
	}
	for _, l := range desired {
		mark(l)
		keep[l] = true // a wanted line can be a container itself (afi-safi ipv4)
	}
	var out []string
	done := map[string]bool{}
	for _, l := range running {
		if !had[l] || want[l] || keep[l] {
			continue
		}
		target := l
		eachPrefix(l, func(p string) bool {
			if have[p] && !keep[p] {
				target = p
				return false
			}
			return true
		})
		if !done[target] {
			done[target] = true
			out = append(out, "delete "+strings.TrimPrefix(target, "set "))
		}
	}
	return out
}

// Pruned returns the desired lines that the removals take away with them:
// zebra-rs deletes a container (e.g. "afi-safi ipv4") together with its last
// leaf. Setting them again in the same commit keeps them.
func Pruned(removals, desired []string) []string {
	above := map[string]bool{}
	for _, r := range removals {
		eachPrefix("set "+strings.TrimPrefix(r, "delete "), func(p string) bool { above[p] = true; return true })
	}
	var out []string
	for _, l := range desired {
		if above[l] {
			out = append(out, l)
		}
	}
	return out
}

// eachPrefix calls f with the proper word prefixes of a line, shortest first,
// until it returns false.
func eachPrefix(l string, f func(string) bool) {
	for i := len("set "); i < len(l); i++ {
		if l[i] == ' ' && !f(l[:i]) {
			return
		}
	}
}

// Base describes the existing (base) configuration open-dci adds to.
type Base struct {
	Identity
	VRFInstances map[string]bool   // VRFs with a "router bgp vrf <name>" instance
	L3VNIs       map[uint32]string // VNI → VRF
	// ImportRTs: the EVPN import route targets per VRF, also open-dci's own
	ImportRTs map[string][]string
	// AdvertiseAllVNI: the EVPN address family has "advertise-all-vni",
	// which provisioned L3VNIs need to be announced as EVPN type-5.
	AdvertiseAllVNI bool
}

// DiscoverBase reads ASN, router ID, the fabric's neighbor-groups and the VRF
// instances from a running configuration. transportVRF may be empty.
func DiscoverBase(running []string, transportVRF string) (Base, error) {
	b := Base{VRFInstances: map[string]bool{}, L3VNIs: map[uint32]string{}, ImportRTs: map[string][]string{}}
	b.Interfaces = map[string]string{}
	groups, evpn := map[string]bool{}, map[string]bool{}
	for _, l := range running {
		f := strings.Fields(l)[1:]
		switch {
		case match(f, "router bgp global as *"):
			asn, err := strconv.ParseUint(f[4], 10, 32)
			if err != nil {
				return b, fmt.Errorf("%q: %w", l, err)
			}
			b.ASN = uint32(asn)
		case match(f, "router bgp global router-id *"):
			b.RouterID = f[4]
		case match(f, "router bgp afi-safi evpn advertise-all-vni true"):
			b.AdvertiseAllVNI = true
		case match(f, "router bgp interface-neighbor * neighbor-group *"):
			groups[f[5]] = true
			b.Interfaces[f[3]] = f[5]
		case match(f, "router bgp neighbor-group * afi-safi evpn enabled true"):
			evpn[f[3]] = true
		case match(f, "vrf * evpn route-target import *"):
			b.ImportRTs[f[1]] = append(b.ImportRTs[f[1]], f[5])
		case match(f, "vrf * evpn route-target export *"):
			if f[1] == transportVRF {
				b.TransportRTs = append(b.TransportRTs, f[5])
			}
		}
		if len(f) >= 4 && match(f[:4], "router bgp vrf *") {
			b.VRFInstances[f[3]] = true
			if match(f[4:], "afi-safi evpn l3vni *") {
				if v, err := strconv.ParseUint(f[7], 10, 32); err == nil {
					b.L3VNIs[uint32(v)] = f[3]
				}
			}
		}
	}
	for g := range groups {
		if evpn[g] {
			b.FabricGroups = append(b.FabricGroups, g)
		}
	}
	slices.Sort(b.FabricGroups)
	if b.ASN == 0 {
		return b, fmt.Errorf("no BGP instance (router bgp global as) in the running configuration")
	}
	return b, nil
}

// match compares words with a pattern in which "*" stands for any one word.
func match(words []string, pattern string) bool {
	p := strings.Fields(pattern)
	if len(p) != len(words) {
		return false
	}
	for i := range p {
		if p[i] != "*" && p[i] != words[i] {
			return false
		}
	}
	return true
}
