//go:build e2e

package lab

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// The gateways export metrics and events with OpenTelemetry to the Collector
// on the core (node.yaml), which writes them to files as OTLP JSON lines.

type otlpAttrs []struct {
	Key   string
	Value struct{ StringValue string }
}

func (a otlpAttrs) get(key string) string {
	for _, kv := range a {
		if kv.Key == key {
			return kv.Value.StringValue
		}
	}
	return ""
}

type otlpResource struct{ Attributes otlpAttrs }

// exportedMetric returns the last value of an exported gauge of a gateway.
func exportedMetric(gw, name string) (value float64, err error) {
	// every gateway exports every 2 s, each into a line of its own or batched
	out, err := lab.Exec("core", "tail", "-n", "40", "/tmp/otel-metrics.json")
	if err != nil {
		return 0, err
	}
	found := false
	for _, l := range strings.Split(out, "\n") {
		var line struct {
			ResourceMetrics []struct {
				Resource     otlpResource
				ScopeMetrics []struct {
					Metrics []struct {
						Name  string
						Gauge struct {
							DataPoints []struct{ AsDouble float64 }
						}
					}
				}
			}
		}
		if json.Unmarshal([]byte(l), &line) != nil {
			continue // cut off while it is written
		}
		for _, rm := range line.ResourceMetrics {
			if rm.Resource.Attributes.get("host.name") != gw || rm.Resource.Attributes.get("service.name") != "open-dci" {
				continue
			}
			for _, sm := range rm.ScopeMetrics {
				for _, m := range sm.Metrics {
					if m.Name == name && len(m.Gauge.DataPoints) > 0 {
						value, found = m.Gauge.DataPoints[0].AsDouble, true
					}
				}
			}
		}
	}
	if !found {
		return 0, fmt.Errorf("%s: %s not exported", gw, name)
	}
	return value, nil
}

// locatorEvents counts a gateway's exported open_dci.locator.changed events
// with the given state.
func locatorEvents(gw, state string) (n int, err error) {
	out, err := lab.Exec("core", "cat", "/tmp/otel-events.json")
	if err != nil {
		return 0, err
	}
	for _, l := range strings.Split(out, "\n") {
		var line struct {
			ResourceLogs []struct {
				Resource  otlpResource
				ScopeLogs []struct {
					LogRecords []struct {
						EventName  string
						Attributes otlpAttrs
					}
				}
			}
		}
		if json.Unmarshal([]byte(l), &line) != nil {
			continue
		}
		for _, rl := range line.ResourceLogs {
			if rl.Resource.Attributes.get("host.name") != gw {
				continue
			}
			for _, sl := range rl.ScopeLogs {
				for _, r := range sl.LogRecords {
					if r.EventName == "open_dci.locator.changed" && r.Attributes.get("open_dci.locator.state") == state {
						n++
					}
				}
			}
		}
	}
	return n, nil
}

func moreLocatorEvents(gw, state string, than int) func() error {
	return func() error {
		n, err := locatorEvents(gw, state)
		if err == nil && n <= than {
			err = fmt.Errorf("%s: %d events \"locator %s\", want more than %d", gw, n, state, than)
		}
		return err
	}
}

func TestOpenTelemetry(t *testing.T) {
	for _, gw := range allGateways() {
		t.Run(gw, func(t *testing.T) {
			t.Parallel()
			waitFor(t, converge, func() error {
				v, err := exportedMetric(gw, "open_dci_healthy")
				if err == nil && v != 1 {
					err = fmt.Errorf("%s: exported open_dci_healthy is %v", gw, v)
				}
				return err
			})
			// since the deploy
			waitFor(t, converge, moreLocatorEvents(gw, "announced", 0))
		})
	}
}

// A collector that hangs (it accepts connections, but never answers) doesn't
// affect a gateway: it keeps reconciling, stays healthy and can be drained.
// Once the collector is back, so are the events.
func TestOpenTelemetryCollectorOutage(t *testing.T) {
	const gw = "gw-c2"
	waitFor(t, converge, healthzSays(gw, 200, "announced"))
	if _, err := lab.Exec("core", "pkill", "-STOP", "otelcol"); err != nil {
		t.Fatal(err)
	}
	resume := func() { lab.Exec("core", "pkill", "-CONT", "otelcol") }
	defer resume()

	waitReconciles(t, gw, 2)
	waitFor(t, converge, healthzSays(gw, 200, "announced"))
	defer opendci(gw, "undrain")
	if err := opendci(gw, "drain"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, converge, healthzSays(gw, 200, "drained"))

	resume()
	before, err := locatorEvents(gw, "announced")
	if err != nil {
		t.Fatal(err)
	}
	if err := opendci(gw, "undrain"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, converge, healthzSays(gw, 200, "announced"))
	waitFor(t, converge, moreLocatorEvents(gw, "announced", before))
}
