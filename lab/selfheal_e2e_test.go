//go:build e2e

package lab

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// open-dci adds to the gateway's base config. When the base system rewrites its
// config, the gateway must come back on its own within a few reconcile
// intervals (10 s in the lab).
const heal = 60 * time.Second

func opendci(node string, args ...string) error {
	_, err := lab.Exec(node, append([]string{"/usr/local/bin/open-dci"}, append(args, "-c", "/etc/open-dci/config.yaml")...)...)
	return err
}

func TestGatewaysHealthy(t *testing.T) {
	for _, gw := range append(append(append([]string{}, pairA...), pairB...), pairC...) {
		t.Run(gw, func(t *testing.T) {
			t.Parallel()
			// "status" exits non-zero unless drift-free, kernel in place, peers
			// Established and a SID allocated for every network
			waitFor(t, heal, func() error { return opendci(gw, "status") })
		})
	}
}

// reloadBase replaces the whole configuration with the base config, as a
// configuration management does that owns the file: all of open-dci's lines go,
// and zebra-rs deletes the tenants' VRF devices with them.
const reloadBase = "vtyctl apply -f /etc/zebra-rs/zebra-rs.yaml"

func TestSelfHealAfterReload(t *testing.T) {
	for _, gw := range []string{"gw-a1", "gw-b1"} {
		t.Run(gw, func(t *testing.T) {
			if out, err := lab.Exec(gw, "sh", "-c", reloadBase); err != nil || strings.TrimSpace(out) != "applied" {
				t.Fatalf("reload: %v %s", err, out)
			}
			if out, _ := lab.ZebraConfig(gw); strings.Contains(out, "locator DCI") {
				t.Log("note: open-dci re-applied before the check ran")
			}
			waitFor(t, heal, func() error { return opendci(gw, "status") })
			waitFor(t, heal, func() error { return lab.Ping("m-a", mB.v4, 0) })
			waitFor(t, heal, func() error { return lab.Ping("m-b", mA.v6, 0) })
		})
	}
}

// zebra-rs crashes, or is restarted: it comes back with the base config only,
// and open-dci adds its part again. The partner carries the traffic meanwhile.
func TestRoutingDaemonRestart(t *testing.T) {
	for _, c := range []struct{ gw, signal string }{{"gw-a1", "-KILL"}, {"gw-b1", "-TERM"}} {
		t.Run(c.gw+c.signal, func(t *testing.T) {
			before, err := lab.Exec(c.gw, "pgrep", "-x", "zebra-rs")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := lab.Exec(c.gw, "pkill", c.signal, "-x", "zebra-rs"); err != nil {
				t.Fatal(err)
			}
			waitFor(t, heal, func() error {
				now, err := lab.Exec(c.gw, "pgrep", "-x", "zebra-rs")
				if err != nil || now == before {
					return fmt.Errorf("%s: zebra-rs not restarted yet: %v", c.gw, err)
				}
				return nil
			})
			waitFor(t, heal, func() error { return opendci(c.gw, "status") })
			waitReconciles(t, c.gw, 2)
			if err := opendci(c.gw, "status"); err != nil {
				t.Errorf("not stable: %v", err)
			}
			pingFlows(t, "v4", "v6")
		})
	}
}

// The base system reloads while open-dci reconciles: whichever commit comes
// last, the gateway ends up complete.
func TestReloadDuringApply(t *testing.T) {
	const gw = "gw-a1"
	for i := range 3 {
		if out, err := lab.Exec(gw, "sh", "-c", reloadBase+" & /usr/local/bin/open-dci apply -c /etc/open-dci/config.yaml 2>&1; wait"); err != nil {
			t.Logf("round %d (ignored): %v %s", i, err, out)
		}
		waitFor(t, heal, func() error { return opendci(gw, "status") })
	}
	waitFor(t, heal, func() error { return lab.Ping("m-a", mB.v4, 0) })
	waitFor(t, heal, func() error { return lab.Ping("m-b2", mA2.v4, 0) })
}

// Something (e.g. a networkd restart) resets the DCI devices to the base config's
// 9000; open-dci must raise them again, or full-size packets are black-holed.
func TestSelfHealMTU(t *testing.T) {
	for _, dev := range []string{"br104100", "vni104100"} {
		if _, err := lab.Exec("gw-a1", "ip", "link", "set", dev, "mtu", "9000"); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, heal, func() error { return opendci("gw-a1", "status") })
	waitFor(t, heal, func() error { return lab.Ping("m-a", mB.v6, 9000-48) })
}

// Lines open-dci applied earlier but no longer wants (here: a peer dropped
// from the config) must be removed, without touching the base config. The
// extra peer is applied once by hand; the sidecar, running with the real
// config and sharing the state file, has to clean it up.
func TestRemovesStaleConfig(t *testing.T) {
	const extra = "fd00:dc1:ff::d1"
	if _, err := lab.Exec("gw-a1", "sh", "-c",
		`sed 's/^peers:.*$/peers:\n  - {address: "`+extra+`", asn: 4200000032}/' /etc/open-dci/config.yaml > /tmp/extra.yaml`); err != nil {
		t.Fatal(err)
	}
	if _, err := lab.Exec("gw-a1", "/usr/local/bin/open-dci", "apply", "-c", "/tmp/extra.yaml"); err != nil {
		t.Fatal(err)
	}
	if out, _ := lab.ZebraConfig("gw-a1"); !containsAll(out, "neighbor "+extra+" remote-as") {
		t.Fatalf("extra peer was not applied:\n%s", out)
	}
	waitFor(t, heal, func() error {
		out, err := lab.ZebraConfig("gw-a1")
		if err != nil {
			return err
		}
		if containsAll(out, extra) {
			return fmt.Errorf("stale peer %s still configured", extra)
		}
		return nil
	})
	waitFor(t, heal, func() error { return opendci("gw-a1", "status") })
	waitFor(t, heal, func() error { return lab.Ping("m-a", mB.v4, 0) })
}
