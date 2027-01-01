package gateway

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mwindower/open-dci/internal/zebra"
)

func TestEVPNReady(t *testing.T) {
	up := func(ms int64) bgpPeer { return bgpPeer{State: "Established", EstablishedMsec: ms} }
	down := bgpPeer{State: "Active"}
	for _, c := range []struct {
		name  string
		peers []bgpPeer
		want  bool
	}{
		{"no neighbors", nil, false},
		{"sessions down", []bgpPeer{down}, false},
		{"just up", []bgpPeer{up(800), down}, false},
		{"one exit settled", []bgpPeer{down, up(3100)}, true},
		{"second exit just back", []bgpPeer{up(60000), up(100)}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := evpnReady(c.peers)
			if r.Ready != c.want {
				t.Fatalf("ready = %v (%s), want %v", r.Ready, r.Reason, c.want)
			}
			if !r.Ready && r.Reason == "" {
				t.Fatal("not ready without a reason")
			}
		})
	}
}

// fakeVtyctl is a vtyctl that prints the given file for every show command.
func fakeVtyctl(t *testing.T, file string) zebra.Vtyctl {
	t.Helper()
	abs, err := filepath.Abs(file)
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "vtyctl")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ncat '"+abs+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return zebra.Vtyctl{Path: bin}
}

func TestReadinessFromSummary(t *testing.T) {
	g := &Gateway{Zebra: fakeVtyctl(t, "testdata/gw-b1.summary.json")}
	if r := g.readiness(); !r.Ready {
		t.Fatalf("not ready: %s", r.Reason)
	}
	peers, err := g.bgpPeers()
	if err != nil || len(peers[afEVPN]) != 2 || len(peers[afVPNv4]) != 2 || len(peers[afVPNv6]) != 2 || peers[afVPNv4][0].Neighbor != "10.0.1.14" {
		t.Fatalf("peers: %+v, %v", peers, err)
	}
	// zebra-rs can't be asked: the last state stays
	g.Zebra.Path = "/nonexistent"
	if r := g.readiness(); !r.Ready {
		t.Fatal("a failed query withdraws the locator")
	}
}

func TestDrainMarker(t *testing.T) {
	g := &Gateway{StateFile: t.TempDir() + "/applied.conf"}
	if g.Drained() {
		t.Fatal("drained without marker")
	}
	if err := g.SetDrained(true); err != nil || !g.Drained() {
		t.Fatalf("drain: %v", err)
	}
	if err := g.SetDrained(false); err != nil || g.Drained() {
		t.Fatalf("undrain: %v", err)
	}
	if err := g.SetDrained(false); err != nil {
		t.Fatalf("undrain twice: %v", err)
	}
}

// The debounce counts polls, not polls since the last reconcile: Run keeps
// one across its loop, so an interval tick in the middle of a link flap must
// not delay the withhold (CI: the locator stayed announced ~3 s, and the
// sessions came back first).
func TestReadyDebounce(t *testing.T) {
	var d readyDebounce
	// the gate says ready, the sessions went down
	for i := 1; i < readyDebounceN; i++ {
		if d.flip(false, true) {
			t.Fatalf("flipped after %d polls", i)
		}
	}
	// (a reconcile happens here: Run keeps d)
	if !d.flip(false, true) {
		t.Fatalf("no flip after %d polls", readyDebounceN)
	}
	// the gate took it; a new change needs the full count again
	for i := 1; i < readyDebounceN; i++ {
		if d.flip(true, false) {
			t.Fatalf("flipped after %d polls following a flip", i)
		}
	}
	// a poll that agrees with the gate starts over
	if d.flip(false, false) {
		t.Fatal("flipped on an agreeing poll")
	}
	for i := 1; i < readyDebounceN; i++ {
		if d.flip(true, false) {
			t.Fatalf("flipped after %d polls following an agreeing one", i)
		}
	}
	if !d.flip(true, false) {
		t.Fatal("no flip")
	}
}
