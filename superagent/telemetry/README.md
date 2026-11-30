# Run Superagent telemetry locally

Run the local Collector and OpenObserve to read traces and metrics from Core,
MASS, and Superagent Web.

## Start the stack

Set `ZO_ROOT_USER_EMAIL` and `ZO_ROOT_USER_PASSWORD` in your environment before
the first start. Use credentials reserved for this local OpenObserve instance.
Run these commands from the repository root.

```sh
export OPENOBSERVE_AUTHORIZATION="Basic $(printf '%s:%s' "$ZO_ROOT_USER_EMAIL" "$ZO_ROOT_USER_PASSWORD" | base64 | tr -d '\n')"
docker compose -p superagent-telemetry -f superagent/telemetry/compose.yaml up -d
```

Open `http://127.0.0.1:15080` and select the `default` organization. If the
default ports are in use, set the override variables in [Compose](compose.yaml)
and use the matching addresses in the steps below.

## Enable Core telemetry

Set the following environment variables before you run `superagent serve` or
`superagent compose`. Set each exporter to `otlp` to enable its signal. An
unset exporter or one set to `none` leaves its signal disabled.

```sh
export OTEL_TRACES_EXPORTER=otlp
export OTEL_METRICS_EXPORTER=otlp
export OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:14318
bin/superagent serve --config /absolute/run/core.yaml
```

Use the same environment with `bin/superagent compose --config /absolute/run/stack.yaml`.
The default protocol is `http/protobuf`. To send traces to a separate gRPC
receiver, set these variables in the startup environment:

```sh
export OTEL_EXPORTER_OTLP_TRACES_PROTOCOL=grpc
export OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=https://collector.example.com:4317
```

Set `OTEL_EXPORTER_OTLP_<SIGNAL>_PROTOCOL`, `_ENDPOINT`, `_HEADERS`, or
`_TIMEOUT` to override the common OTLP variables for `TRACES` or `METRICS`.
HTTP exports use the full signal URL when you specify a signal endpoint.
If you set the common `OTEL_EXPORTER_OTLP_ENDPOINT`, Core appends
`/v1/traces` or `/v1/metrics` for HTTP. The URL scheme selects TLS for both
protocols. See the [OTLP exporter configuration](https://opentelemetry.io/docs/specs/otel/protocol/exporter/).

Embedded MASS uses Core's trace and metric providers. For standalone `massd`,
set the same export variables in the daemon environment. Submit a Message or
open Superagent Web to generate requests. Use
`OTEL_METRIC_EXPORT_INTERVAL=1000` to shorten the metric export interval for a
smoke test.

## Query Core telemetry

In **Traces**, search by the Message's `trace_id` across services. A Message
submission produces `POST /apis/core/v1/trigger-messages` and its `superagent.message.admit`
child span. A single-source workflow continues through role input, routing, Issue
creation, Issue Session preparation, and the Report. The trace can also include
MASS RPC, Service, and SDK spans.

Use these PromQL expressions in **Metrics**.

```promql
sum by (http_route) (http_server_request_duration_count{service_name="superagent-core"})
sum by (superagent_outcome) (superagent_core_operation_duration_count{service_name="superagent-core",superagent_operation="message.admit"})
```

The first expression groups HTTP requests by route template. The second shows
each admission outcome separately.

To count authenticated MCP tool attempts over the selected interval, group the
tool duration histogram by role, tool, and result.

```promql
sum by (superagent_role, superagent_tool, superagent_outcome) (
  increase(superagent_mcp_tool_duration_count{service_name="superagent-core"}[1h])
)
```

Each authenticated `tools/call` attempt contributes one observation, including
business errors and retries. Initialization and tool discovery contribute to
the HTTP request metrics.

Filter `POST /apis/mcp/core_tools` spans by `superagent.caller.id` and `superagent.role`.
For an Issue, use its Topic and SessionBinding IDs to follow role calls.
Tool attempt metrics are independent of trace sampling.

## Query process and Go runtime metrics

Set `metricsQuery.endpoint` to the full HTTP or HTTPS range query URL ending in
`/api/v1/query_range`. For OpenObserve, use
`http://127.0.0.1:15080/api/default/prometheus/api/v1/query_range`.
Keep any proxy prefix and replace `default` with your organization.
Core uses the configured path and adds the query parameters. The URL must
omit credentials, a query string, and a fragment.
Set the section at the top level for [`serve`](../config.example.yaml) and under
`core` for [`compose`](../compose.example.yaml).

Core rejects a base URL at startup. If a previous configuration uses a base
URL for `metricsQuery.endpoint`, remove any trailing slash and append
`/api/v1/query_range` before starting Core.

In **Metrics**, filter process charts by service and instance. For MCP
failure rate, group or filter by role, tool, or action. The denominator
includes all outcomes.

Metrics are sampled with `OTEL_METRICS_EXPORTER=otlp` even when the service is
idle. Embedded MASS shares the `superagent-core` process and its process
measurements, including in Compose. Standalone `massd` uses
`service_name="massd"`. Use `service_instance_id` to select one deployment
instance. A restart creates a new instance ID.

In OpenObserve, use a rate window that spans multiple export intervals.

```promql
sum by (service_name, service_instance_id) (
  rate(process_cpu_time{service_name=~"massd|superagent-core"}[5m])
)
process_memory_usage{service_name=~"massd|superagent-core"}
go_goroutine_count{service_name=~"massd|superagent-core"}
```

A missing OS sample produces a gap. Use the [process collectors](../../massd/pkg/processmetrics/)
for instrument names and units. Use deployment monitoring for host, container,
and Agent subprocess measurements.

### Send Core metrics directly to Prometheus

Save the following in `prometheus.yaml`. This configuration was tested with
Prometheus 3.16.0. The translation strategy keeps the metric names used by the
Core charts. The promoted attributes supply the chart labels `service_name`
and `service_instance_id`.

```yaml
otlp:
  translation_strategy: UnderscoreEscapingWithoutSuffixes
  promote_resource_attributes:
    - service.name
    - service.instance.id
  convert_histograms_to_nhcb: false
```

Start Prometheus on the loopback interface with its OTLP receiver enabled.

```sh
prometheus --config.file=prometheus.yaml --storage.tsdb.path=./prometheus-data \
  --web.listen-address=127.0.0.1:9090 --web.enable-otlp-receiver
```

Set `metricsQuery.endpoint` to `http://127.0.0.1:9090/api/v1/query_range` in the
Core YAML. Run `superagent serve` or `superagent compose` with these variables.

```sh
export OTEL_METRICS_EXPORTER=otlp
export OTEL_EXPORTER_OTLP_METRICS_PROTOCOL=http/protobuf
export OTEL_EXPORTER_OTLP_METRICS_ENDPOINT=http://127.0.0.1:9090/api/v1/otlp/v1/metrics
```

The Core charts query these metric names and units. Keep the histogram in
classic `_count` and `_bucket` form and export cumulative data.

| Chart | Prometheus metric | Chart unit |
| --- | --- | --- |
| CPU | `process_cpu_time` | CPU seconds per second |
| RSS | `process_memory_usage` | Bytes |
| Goroutines | `go_goroutine_count` | Goroutines |
| File descriptors | `process_unix_file_descriptor_count` | Open file descriptors |
| MCP call rate | `superagent_mcp_tool_duration_count` | Calls per second |
| MCP failure rate | `superagent_mcp_tool_duration_count` | Fraction from 0 to 1 |
| MCP P95 | `superagent_mcp_tool_duration_bucket` | Seconds |

Process charts use `service_name` and `service_instance_id`. MCP charts
select `service_name="superagent-core"` and use `superagent_role`,
`superagent_tool`, `superagent_action`, and `superagent_outcome`. If your
deployment uses a different naming convention, use collector transforms or
recording rules to expose these metric and label names.
See the [Prometheus OTLP receiver guide](https://prometheus.io/docs/guides/opentelemetry/).

### Migrate OpenObserve query configuration

Replace the legacy `openobserve` section before starting the new binary.
Core rejects the legacy key even when its value is empty or the new sections
are present.

The following example keeps the original OpenObserve backend and a custom
trace stream. For Compose, indent both sections under `core`.

```yaml
metricsQuery:
  endpoint: http://127.0.0.1:15080/api/default/prometheus/api/v1/query_range
  credentialFile: ./secrets/openobserve-login.txt
traceQuery:
  backend: openobserve
  endpoint: http://127.0.0.1:15080/api/default
  stream: mass_traces
  credentialFile: ./secrets/openobserve-login.txt
```

| Legacy field | New configuration |
| --- | --- |
| `endpoint` | Keep the original URL and any proxy prefix. Append `/api/<organization>` for `traceQuery.endpoint`. Append `/prometheus/api/v1/query_range` to that URL for `metricsQuery.endpoint`. |
| `organization` | Use the organization name in each endpoint. Use `default` if the old field was empty or omitted. |
| `stream` | Copy a custom stream to `traceQuery.stream`. Omit the field for the `default` stream. |
| `credentialFile` | Copy the path into each section that needs Basic Auth. Resolve relative paths from the YAML location. Both sections may use the same private regular file with the username and password on separate lines. |

1. Save the old binary and YAML as a pair. Prepare a separate copy of the
   YAML with the new sections. Include either section independently if you
   only need one query. Query configuration is independent of OTLP export.
2. Start the new binary with the new YAML and an isolated data directory.
   Read a known Trace ID and a Metrics window with samples through the
   [Core telemetry API](../API.md#telemetry-and-resource-associations).
   A valid request to an omitted query returns `409`.
3. Deploy the new binary and YAML together. Read both configured queries
   again. If validation fails, restore the old binary and old YAML together.

With the same OpenObserve endpoints and stream, existing spans and metrics
remain available from their original backend. A different backend can only
return data that it has received.

## Enable Superagent Web telemetry

Build Superagent with `mise run superagent:build`. At startup the browser
reads the signals enabled by Core. It posts those signals to the same origin.
Core filters browser telemetry, sets `service.name=superagent-web`, and uses
its configured HTTP or gRPC exporter destination and credentials to forward
each signal.

When upgrading an existing deployment, remove `VITE_SUPERAGENT_WEB_TELEMETRY`
from the build and `SUPERAGENT_WEB_OTLP_ENDPOINT` from the runtime environment.
Use the standard OTLP settings above for both server and browser telemetry.
The example Collector accepts HTTP on local port 14318 and gRPC on 14317.
If you previously configured a dedicated browser receiver, remove it and its
pipelines after Core begins forwarding to the shared receiver.

Open a Superagent Web view and search **Traces** for `service_name = superagent-web`.
An `observer.http` client span and its Core server span share a trace ID. Web
keeps the `superagent.observer.*` span and metric attribute names. Update the
service filter in queries for newly exported data. The view histogram measures
data loads, including refreshes, by view.

```promql
sum by (superagent_observer_api) (http_client_request_duration_count{service_name="superagent-web"})
sum by (superagent_observer_view) (superagent_observer_view_duration_count{service_name="superagent-web"})
```

## Find a trace from a Core record

For OpenObserve, set `traceQuery.backend: openobserve` and use the HTTP or
HTTPS organization URL for `traceQuery.endpoint`. Keep any proxy prefix.
Set `traceQuery.stream` if the spans are stored in a stream other than
`default`.

To query Tempo and Prometheus, use their query API base URLs. For a Tempo
microservices deployment, use the query frontend URL. Keep any proxy prefix.
For Compose, put both sections under `core`.

```yaml
metricsQuery:
  endpoint: http://127.0.0.1:9090/api/v1/query_range
traceQuery:
  backend: tempo
  endpoint: http://127.0.0.1:3200
```

Core appends `/api/v2/traces/<traceId>` to the Tempo endpoint. Omit `stream`
and `organization` from the Tempo configuration. If either query endpoint
requires Basic Auth, set `credentialFile` in that section to a private regular
file with the username and password on separate lines. Relative paths start
at the configuration file's directory. Send spans to Tempo's OTLP receiver
using the [Core OTLP settings](#enable-core-telemetry). Send metrics using
the [Prometheus OTLP receiver example](#send-core-metrics-directly-to-prometheus).
See the [Tempo v2 query API](https://grafana.com/docs/tempo/latest/api_docs/#query-v2).

Open a Message, Internal Event, Scheduled Task, SessionBinding, or Outbox record
in Superagent Web Diagnostics. Select its Trace ID to open the waterfall
when `traceQuery` is configured.
Core saves the trace association with its business record when tracing is
enabled and reads saved associations after export is disabled. A singleton
dispatch continues its source trace. A batch links the source traces, so search
for the linked Trace IDs when the whole batch is absent from a single waterfall.
Role tools can continue a validated source event with `triggerEventId`. A saved
Trace ID can outlive its sampled or retained spans.

## Stop the stack

```sh
docker compose -p superagent-telemetry -f superagent/telemetry/compose.yaml down
```

Compose keeps the project volume. The `--volumes` flag also removes the local
OpenObserve data for that project.

See the [OpenTelemetry OTLP exporter configuration](https://opentelemetry.io/docs/languages/sdk-configuration/otlp-exporter/)
and [OpenObserve Collector guide](https://openobserve.ai/opentelemetry/collector/)
for the transport and authentication settings.
