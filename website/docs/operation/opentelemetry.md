# OpenTelemetry

`open-dci run` can export its metrics and events with
[OpenTelemetry](https://opentelemetry.io), as OTLP over HTTP, to an OpenTelemetry Collector
or any backend that speaks OTLP. It is off by default and independent of
[`--listen`](metrics.md); both can run at the same time.

## Enable it

Set the endpoint in the environment of `open-dci run`:

```sh
OTEL_EXPORTER_OTLP_ENDPOINT=https://collector.example:4318
```

With the systemd unit, put the variables into `/etc/open-dci/environment` (one `NAME=value`
per line, mode `0600` if it contains credentials) and restart the service. With the
container, pass them with `-e` or `--env-file`.

OpenTelemetry's standard variables apply, among them:

| Variable | Default | Meaning |
|---|---|---|
| `OTEL_EXPORTER_OTLP_ENDPOINT` | – | Base URL, `http://` or `https://`. Unset: no export. |
| `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT`, `..._LOGS_ENDPOINT` | – | Full URL for one signal, e.g. to export only events. |
| `OTEL_METRICS_EXPORTER`, `OTEL_LOGS_EXPORTER` | `otlp` | `none` turns metrics or events off. |
| `OTEL_EXPORTER_OTLP_HEADERS` | – | E.g. `authorization=Bearer%20<token>`. |
| `OTEL_EXPORTER_OTLP_CERTIFICATE` | system CAs | CA file for the collector's certificate. |
| `OTEL_METRIC_EXPORT_INTERVAL` | `60000` | Milliseconds between two metric exports. |
| `OTEL_RESOURCE_ATTRIBUTES` | – | Further attributes, e.g. `deployment.environment.name=prod`. |

Only `http/protobuf` is supported, not gRPC (port 4317). With an invalid setting, open-dci
logs an error and runs without the export.

Every record carries `service.name` (`open-dci`), `service.version`, `service.instance.id`
(the gateway's loopback) and `host.name`.

## What is exported

**Metrics:** the same as on [`/metrics`](metrics.md), with the same names.

**Events:** log records with an event name, sent about a second after open-dci notices the
change:

| Event | When | Attributes |
|---|---|---|
| `open_dci.locator.changed` | the locator is `announced`, `withheld`, `withdrawn` or `drained` | `open_dci.locator.state`, `open_dci.locator.previous_state`, `open_dci.reason` |
| `open_dci.peer.up`, `open_dci.peer.down` | a VPN session is established or not; once per peer after the start | `open_dci.peer`, `open_dci.peer.state` |
| `open_dci.frr.applied` | missing FRR lines were added (a new network, or drift repaired) | `open_dci.frr.lines` |
| `open_dci.frr.removed` | stale FRR lines were removed | |
| `open_dci.reconcile.failed`, `open_dci.reconcile.recovered` | reconciles start to fail (or fail for another reason), or work again | `error.message` |
| `open_dci.bestpath.recovered` | routes without a best path were repaired | `open_dci.prefixes` |
| `open_dci.network.skipped`, `open_dci.network.unskipped` | an [API](api.md) network can't be applied, or no longer counts as skipped | `open_dci.vrf`, `open_dci.group`, `open_dci.reason` |

Peers and skipped networks are compared after every reconcile (`-i`, default 10 s): a
session that fails and returns in between causes no event.

## If the collector fails

The gateway never waits for the collector. Events go into a queue of 2048 records and are
lost while it is full. Only answers that ask for it (HTTP 429, 502, 503, 504) are retried,
for up to a minute; if the collector can't be reached or doesn't answer, that batch of
events is lost. Metrics just continue with the next export. open-dci logs failed exports at
most every 5 minutes. When it stops, it sends what is queued, for at most 3 seconds.

## Routes

open-dci doesn't export individual BGP routes. For those, FRR has the BGP Monitoring
Protocol ([BMP](https://docs.frrouting.org/en/latest/bmp.html)), which belongs into the
gateway's base configuration; it isn't tested with open-dci.
