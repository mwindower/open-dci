package telemetry

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	collogs "go.opentelemetry.io/proto/slim/otlp/collector/logs/v1"
	colmetrics "go.opentelemetry.io/proto/slim/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/proto"

	"github.com/mwindower/open-dci/internal/config"
	"github.com/mwindower/open-dci/internal/gateway"
)

func status(peerState string, skipped ...config.Skipped) *gateway.Status {
	return &gateway.Status{
		Health: gateway.Health{OK: true},
		Peers:  []gateway.PeerStatus{{Address: "uplink0", State: peerState}},
		API:    &gateway.APIStatus{Skipped: skipped},
	}
}

func TestEvents(t *testing.T) {
	sk := config.Skipped{VRF: "vrf1", Group: "g", Reason: "VNI in use"}
	other := config.Skipped{VRF: "vrf1", Group: "g", Reason: "invalid"}
	same := status("Established")
	for _, c := range []struct {
		name     string
		old, cur gateway.Snapshot
		want     string
	}{
		{"nothing", gateway.Snapshot{Status: same, Reconciles: 1}, gateway.Snapshot{Status: same, Reconciles: 2}, ""},
		{"same content, new status", gateway.Snapshot{Status: status("Established", sk)}, gateway.Snapshot{Status: status("Established", sk)}, ""},
		{"initial state", gateway.Snapshot{}, gateway.Snapshot{Locator: "withheld", Status: status("Active")}, "locator.changed peer.down"},
		{"announced", gateway.Snapshot{Locator: "withheld"}, gateway.Snapshot{Locator: "announced"}, "locator.changed"},
		{"peer up", gateway.Snapshot{Status: status("Active")}, gateway.Snapshot{Status: status("Established")}, "peer.up"},
		{"peer down", gateway.Snapshot{Status: status("Established")}, gateway.Snapshot{Status: status("Idle")}, "peer.down"},
		{"down stays down", gateway.Snapshot{Status: status("Idle")}, gateway.Snapshot{Status: status("Connect")}, ""},
		{"applied and removed", gateway.Snapshot{}, gateway.Snapshot{Applies: 1, LastApplied: 3, Removals: 1}, "frr.applied frr.removed"},
		{"best path", gateway.Snapshot{}, gateway.Snapshot{BestPathRecoveries: 2}, "bestpath.recovered"},
		{"reconcile fails", gateway.Snapshot{}, gateway.Snapshot{LastError: "x"}, "reconcile.failed"},
		{"keeps failing", gateway.Snapshot{LastError: "x"}, gateway.Snapshot{LastError: "x"}, ""},
		{"reconcile recovers", gateway.Snapshot{LastError: "x"}, gateway.Snapshot{}, "reconcile.recovered"},
		{"skipped", gateway.Snapshot{Status: same}, gateway.Snapshot{Status: status("Established", sk)}, "network.skipped"},
		{"skipped for another reason", gateway.Snapshot{Status: status("Established", sk)}, gateway.Snapshot{Status: status("Established", other)}, "network.skipped"},
		{"unskipped", gateway.Snapshot{Status: status("Established", sk)}, gateway.Snapshot{Status: same}, "network.unskipped"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var got []string
			for _, e := range events(c.old, c.cur) {
				got = append(got, strings.TrimPrefix(e.name, "open_dci."))
			}
			if s := strings.Join(got, " "); s != c.want {
				t.Errorf("got %q, want %q", s, c.want)
			}
		})
	}
}

// collector is an OTLP/HTTP endpoint that records names.
type collector struct {
	mu              sync.Mutex
	metrics, events []string
	service         map[string]string
	auth            string
}

func (c *collector) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body io.Reader = r.Body
	if r.Header.Get("Content-Encoding") == "gzip" {
		body, _ = gzip.NewReader(r.Body)
	}
	raw, _ := io.ReadAll(body)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.auth = r.Header.Get("Authorization")
	switch r.URL.Path {
	case "/v1/metrics":
		var req colmetrics.ExportMetricsServiceRequest
		_ = proto.Unmarshal(raw, &req)
		for _, rm := range req.ResourceMetrics {
			for _, sm := range rm.ScopeMetrics {
				for _, m := range sm.Metrics {
					c.metrics = append(c.metrics, m.Name)
				}
			}
		}
	case "/v1/logs":
		var req collogs.ExportLogsServiceRequest
		_ = proto.Unmarshal(raw, &req)
		for _, rl := range req.ResourceLogs {
			c.service = map[string]string{}
			for _, a := range rl.Resource.Attributes {
				c.service[a.Key] = a.Value.GetStringValue()
			}
			for _, sl := range rl.ScopeLogs {
				for _, l := range sl.LogRecords {
					c.events = append(c.events, l.EventName)
				}
			}
		}
	}
	w.Header().Set("Content-Type", "application/x-protobuf")
}

func quiet() *slog.Logger { return slog.New(slog.DiscardHandler) }

// Stopping flushes: metrics and events of a short run arrive.
func TestExport(t *testing.T) {
	c := &collector{}
	srv := httptest.NewServer(c)
	defer srv.Close()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", srv.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "authorization=Bearer x")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "deployment.environment.name=lab")
	mon := &gateway.Monitor{}
	stop, err := Start(t.Context(), mon, "v1", "fd00::1", quiet())
	if err != nil {
		t.Fatal(err)
	}
	mon.Publish(gateway.Snapshot{Locator: "announced", Status: status("Established"), StatusTime: time.Now(), Interval: time.Second})
	stop()

	c.mu.Lock()
	defer c.mu.Unlock()
	if want := []string{"open_dci.locator.changed", "open_dci.peer.up"}; !slices.Equal(c.events, want) {
		t.Errorf("events %v, want %v", c.events, want)
	}
	for _, m := range []string{"open_dci_healthy", "open_dci_reconciles_total", "open_dci_peer_established"} {
		if !slices.Contains(c.metrics, m) {
			t.Errorf("metric %s missing in %v", m, c.metrics)
		}
	}
	for k, v := range map[string]string{"service.name": "open-dci", "service.version": "v1", "service.instance.id": "fd00::1", "deployment.environment.name": "lab"} {
		if c.service[k] != v {
			t.Errorf("resource %s = %q, want %q", k, c.service[k], v)
		}
	}
	if c.auth != "Bearer x" {
		t.Errorf("header not sent: %q", c.auth)
	}
}

// A collector that accepts connections but never answers must not hold up the
// gateway: neither while it runs (more events than the queue takes) nor when
// it stops.
func TestHangingCollector(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer srv.Close()
	defer close(release)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", srv.URL)
	mon := &gateway.Monitor{}
	stop, err := Start(t.Context(), mon, "v1", "fd00::1", quiet())
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	for i := range 10000 {
		mon.Publish(gateway.Snapshot{Locator: []string{"announced", "withdrawn"}[i%2]})
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("10000 updates took %s", d)
	}
	start = time.Now()
	stop()
	if d := time.Since(start); d > flushTimeout+2*time.Second {
		t.Errorf("stop took %s", d)
	}
}

func TestEnvironment(t *testing.T) {
	for _, c := range []struct {
		name    string
		env     map[string]string
		enabled bool
		err     string
	}{
		{"off by default", nil, false, ""},
		{"endpoint", map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://c:4318"}, true, ""},
		{"one signal", map[string]string{"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT": "http://c:4318/v1/logs"}, true, ""},
		{"disabled", map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://c:4318", "OTEL_SDK_DISABLED": "true"}, false, ""},
		{"no signal", map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://c:4318", "OTEL_LOGS_EXPORTER": "none", "OTEL_METRICS_EXPORTER": "none"}, false, ""},
		{"no scheme", map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "c:4318"}, true, "want http://"},
		{"grpc", map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://c:4317", "OTEL_EXPORTER_OTLP_PROTOCOL": "grpc"}, true, "only http/protobuf"},
		{"other exporter", map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://c:4318", "OTEL_LOGS_EXPORTER": "console"}, true, "only otlp"},
	} {
		t.Run(c.name, func(t *testing.T) {
			for k, v := range c.env {
				t.Setenv(k, v)
			}
			if Enabled() != c.enabled {
				t.Fatalf("enabled = %v", !c.enabled)
			}
			if c.err == "" {
				return
			}
			if _, err := Start(t.Context(), &gateway.Monitor{}, "v1", "x", quiet()); err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("error %v, want %q", err, c.err)
			}
		})
	}
}

func TestErrorLogIsLimited(t *testing.T) {
	var buf bytes.Buffer
	now := time.Now()
	e := &errorLog{log: slog.New(slog.NewTextHandler(&buf, nil)), now: func() time.Time { return now }}
	for range 5 {
		e.Handle(errors.New("refused"))
	}
	now = now.Add(errorEvery)
	e.Handle(errors.New("refused"))
	if n := strings.Count(buf.String(), "\n"); n != 2 || !strings.Contains(buf.String(), "suppressed=4") {
		t.Errorf("%d lines:\n%s", n, buf.String())
	}
}
