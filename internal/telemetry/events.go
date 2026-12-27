package telemetry

import (
	"slices"
	"time"

	"go.opentelemetry.io/otel/attribute"
	otellog "go.opentelemetry.io/otel/log"

	"github.com/mwindower/open-dci/internal/config"
	"github.com/mwindower/open-dci/internal/gateway"
)

// event is a change worth telling: a name (stable, for queries), a sentence
// and its attributes.
type event struct {
	name     string
	severity otellog.Severity
	body     string
	attrs    []attribute.KeyValue
}

const (
	info  = otellog.SeverityInfo
	warn  = otellog.SeverityWarn
	errSv = otellog.SeverityError
)

func (e event) record(now time.Time) otellog.Record {
	var r otellog.Record
	r.SetEventName(e.name)
	r.SetTimestamp(now)
	r.SetObservedTimestamp(now)
	r.SetSeverity(e.severity)
	r.SetSeverityText(e.severity.String())
	r.SetBody(attribute.StringValue(e.body))
	r.AddAttributes(e.attrs...)
	return r
}

// events returns what changed between two snapshots. The first status after
// the start reports every peer once, as its initial state.
func events(old, cur gateway.Snapshot) []event {
	var out []event
	add := func(name string, sev otellog.Severity, body string, attrs ...attribute.KeyValue) {
		out = append(out, event{"open_dci." + name, sev, body, attrs})
	}

	if cur.Locator != old.Locator {
		sev := info
		if cur.Locator == gateway.LocatorWithdrawn {
			sev = errSv
		}
		add("locator.changed", sev, "locator "+cur.Locator,
			attribute.String("open_dci.locator.state", cur.Locator),
			attribute.String("open_dci.locator.previous_state", old.Locator),
			attribute.String("open_dci.reason", cur.Reason))
	}
	if cur.LastError != old.LastError {
		if cur.LastError != "" {
			add("reconcile.failed", errSv, "reconcile failed", attribute.String("error.message", cur.LastError))
		} else {
			add("reconcile.recovered", info, "reconcile works again")
		}
	}
	if cur.Applies > old.Applies {
		add("frr.applied", info, "missing FRR lines applied", attribute.Int("open_dci.frr.lines", cur.LastApplied))
	}
	if cur.Removals > old.Removals {
		add("frr.removed", info, "stale FRR lines removed")
	}
	if n := cur.BestPathRecoveries - old.BestPathRecoveries; cur.BestPathRecoveries > old.BestPathRecoveries {
		add("bestpath.recovered", warn, "best-path selection re-run for prefixes without best path",
			attribute.Int64("open_dci.prefixes", int64(n)))
	}

	if cur.Status == old.Status || cur.Status == nil {
		return out
	}
	var before gateway.Status
	if old.Status != nil {
		before = *old.Status
	}

	// only "Established or not" counts: a session that is down keeps
	// changing between Idle, Connect and Active
	up := func(p gateway.PeerStatus) bool { return p.State == "Established" }
	for _, p := range cur.Status.Peers {
		i := slices.IndexFunc(before.Peers, func(o gateway.PeerStatus) bool { return o.Address == p.Address })
		if i >= 0 && up(before.Peers[i]) == up(p) {
			continue
		}
		name, sev, body := "peer.up", info, "VPN session to "+p.Address+" is up"
		if !up(p) {
			name, sev, body = "peer.down", warn, "VPN session to "+p.Address+" is down"
		}
		add(name, sev, body,
			attribute.String("open_dci.peer", p.Address),
			attribute.String("open_dci.peer.state", p.State))
	}

	was, is := skipped(&before), skipped(cur.Status)
	for _, sk := range is {
		if !slices.Contains(was, sk) {
			add("network.skipped", warn, "API network "+sk.VRF+" isn't applied",
				attribute.String("open_dci.vrf", sk.VRF),
				attribute.String("open_dci.group", sk.Group),
				attribute.String("open_dci.reason", sk.Reason))
		}
	}
	for _, sk := range was {
		// still skipped, for another reason: reported above
		if !slices.ContainsFunc(is, func(o config.Skipped) bool { return o.VRF == sk.VRF && o.Group == sk.Group }) {
			add("network.unskipped", info, "API network "+sk.VRF+" is no longer skipped (applied or removed)",
				attribute.String("open_dci.vrf", sk.VRF),
				attribute.String("open_dci.group", sk.Group))
		}
	}
	return out
}

func skipped(s *gateway.Status) []config.Skipped {
	if s.API == nil {
		return nil
	}
	return s.API.Skipped
}
