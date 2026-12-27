// Package telemetry exports what "open-dci run" publishes (gateway.Monitor)
// with OpenTelemetry, as OTLP over HTTP: the metrics of /metrics, and events
// (log records with an event name) for the changes between two snapshots.
//
// It is configured with OpenTelemetry's standard environment variables and off
// unless an endpoint is set. The gateway never waits for it: events go into a
// bounded queue that drops records while it is full, and the exporters run in
// their own goroutines.
package telemetry

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	promBridge "go.opentelemetry.io/contrib/bridges/prometheus"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"

	"github.com/mwindower/open-dci/internal/gateway"
	"github.com/mwindower/open-dci/internal/metrics"
)

const (
	// scope is the instrumentation scope of the events.
	scope = "github.com/mwindower/open-dci"
	// flushTimeout bounds how long a stopping gateway waits for the collector.
	flushTimeout = 3 * time.Second
	// errorEvery limits how often failing exports are logged.
	errorEvery = 5 * time.Minute
)

// signalEndpoint returns the endpoint configured for a signal ("METRICS",
// "LOGS"); empty: the signal isn't exported. The exporters read the variables
// themselves (including headers, certificates and timeouts); this only decides
// whether they are created at all, because by default they would send to
// localhost.
func signalEndpoint(signal string) string {
	if strings.EqualFold(os.Getenv("OTEL_SDK_DISABLED"), "true") || os.Getenv("OTEL_"+signal+"_EXPORTER") == "none" {
		return ""
	}
	return cmp.Or(os.Getenv("OTEL_EXPORTER_OTLP_"+signal+"_ENDPOINT"), os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
}

// Enabled reports whether the environment configures an export.
func Enabled() bool { return signalEndpoint("METRICS") != "" || signalEndpoint("LOGS") != "" }

// check refuses what the exporters would silently replace by a default.
func check(signal string) error {
	if e := os.Getenv("OTEL_" + signal + "_EXPORTER"); e != "" && e != "otlp" {
		return fmt.Errorf("OTEL_%s_EXPORTER=%s: only otlp and none are supported", signal, e)
	}
	u, err := url.Parse(signalEndpoint(signal))
	if err != nil {
		return fmt.Errorf("OTLP endpoint: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("OTLP endpoint %q: want http://host:port or https://host:port", u.Redacted())
	}
	proto := cmp.Or(os.Getenv("OTEL_EXPORTER_OTLP_"+signal+"_PROTOCOL"), os.Getenv("OTEL_EXPORTER_OTLP_PROTOCOL"))
	if proto != "" && proto != "http/protobuf" {
		return fmt.Errorf("OTLP protocol %q: only http/protobuf is supported", proto)
	}
	return nil
}

// Start exports mon's metrics and events until stop is called, which flushes
// what is queued (for at most flushTimeout). It sets mon.OnChange, so call it
// before Run. instance identifies the gateway (its loopback).
func Start(ctx context.Context, mon *gateway.Monitor, version, instance string, log *slog.Logger) (stop func(), err error) {
	withMetrics, withLogs := signalEndpoint("METRICS") != "", signalEndpoint("LOGS") != ""
	for signal, on := range map[string]bool{"METRICS": withMetrics, "LOGS": withLogs} {
		if on {
			if err := check(signal); err != nil {
				return nil, err
			}
		}
	}
	res, err := resource.New(ctx,
		resource.WithTelemetrySDK(),
		resource.WithHost(),
		resource.WithAttributes(
			attribute.String("service.name", "open-dci"),
			attribute.String("service.version", version),
			attribute.String("service.instance.id", instance),
		),
		resource.WithFromEnv(), // last: OTEL_SERVICE_NAME and OTEL_RESOURCE_ATTRIBUTES win
	)
	if err != nil {
		return nil, fmt.Errorf("OpenTelemetry resource: %w", err)
	}
	otel.SetErrorHandler(&errorLog{log: log, now: time.Now})

	var shutdown []func(context.Context) error
	if withMetrics {
		exp, err := otlpmetrichttp.New(ctx)
		if err != nil {
			return nil, fmt.Errorf("OTLP metrics: %w", err)
		}
		bridge := promBridge.NewMetricProducer(promBridge.WithGatherer(metrics.Registry(mon, version)))
		mp := sdkmetric.NewMeterProvider(
			sdkmetric.WithResource(res),
			sdkmetric.WithReader(sdkmetric.NewPeriodicReader(exp, sdkmetric.WithProducer(bridge))),
		)
		shutdown = append(shutdown, mp.Shutdown)
	}
	if withLogs {
		exp, err := otlploghttp.New(ctx)
		if err != nil {
			return nil, fmt.Errorf("OTLP logs: %w", err)
		}
		lp := sdklog.NewLoggerProvider(
			sdklog.WithResource(res),
			sdklog.WithProcessor(sdklog.NewBatchProcessor(exp)),
		)
		logger := lp.Logger(scope)
		mon.OnChange = func(old, cur gateway.Snapshot) {
			now := time.Now()
			for _, e := range events(old, cur) {
				logger.Emit(context.Background(), e.record(now))
			}
		}
		shutdown = append(shutdown, lp.Shutdown)
	}
	log.Info("exporting with OpenTelemetry", "metrics", withMetrics, "events", withLogs)
	return func() {
		// ctx is done by now
		ctx, cancel := context.WithTimeout(context.Background(), flushTimeout)
		defer cancel()
		var wg sync.WaitGroup
		for _, f := range shutdown {
			wg.Go(func() { _ = f(ctx) })
		}
		wg.Wait()
	}, nil
}

// errorLog logs the SDK's errors (failed exports), at most one per errorEvery:
// an unreachable collector fails every export.
type errorLog struct {
	log *slog.Logger
	now func() time.Time

	mu         sync.Mutex
	last       time.Time
	suppressed int
}

func (e *errorLog) Handle(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	if !e.last.IsZero() && now.Sub(e.last) < errorEvery {
		e.suppressed++
		return
	}
	e.log.Warn("OpenTelemetry export", "err", err, "suppressed", e.suppressed)
	e.last, e.suppressed = now, 0
}
