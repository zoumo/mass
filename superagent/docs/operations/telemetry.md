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
default ports are in use, set the override variables in [Compose](../../telemetry/compose.yaml)
and use the matching addresses in the steps below.

## Enable Core telemetry

Set the following environment variables before you run `superagent serve` or
`superagent core serve`. Set each exporter to `otlp` to enable its signal. An
unset exporter or one set to `none` leaves its signal disabled.

```sh
export OTEL_TRACES_EXPORTER=otlp
export OTEL_METRICS_EXPORTER=otlp
export OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:14318
bin/superagent serve --core-config /absolute/run/core.yaml --state-dir /absolute/run/deployment
```

Use the same environment with `bin/superagent core serve --config /absolute/run/core.yaml` for a standalone Core.
The default protocol is `http/protobuf`. To send traces to a separate gRPC
receiver, set these variables in the startup environment:

```sh
export OTEL_EXPORTER_OTLP_TRACES_PROTOCOL=grpc
export OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=https://collector.example.com:4317
```

Set `OTEL_EXPORTER_OTLP_<SIGNAL>_PROTOCOL`, `_ENDPOINT`, `_HEADERS`,
`_TIMEOUT`, or TLS certificate variables to override the common OTLP variables
for `TRACES` or `METRICS`. HTTP exports use the full signal URL when you specify
a signal endpoint; if you set the common `OTEL_EXPORTER_OTLP_ENDPOINT`, Core and
`massd` append `/v1/traces` or `/v1/metrics` for HTTP. For gRPC, pass the
receiver URL with its port. The URL scheme selects TLS for both protocols. See
the [OTLP exporter configuration](https://opentelemetry.io/docs/specs/otel/protocol/exporter/).

Set the same export variables in the environment of the independent `massd`.
An already running shared daemon retains its existing telemetry configuration. Submit a Message or
open Superagent Web to generate requests. Use
`OTEL_METRIC_EXPORT_INTERVAL=1000` to shorten the metric export interval for a
smoke test.

## Query Core telemetry

In **Traces**, search by the Message's `trace_id` across services. A Message
submission produces `POST /apis/core/v1/trigger-messages` and its `superagent.message.admit`
child span. A single-source workflow continues through role input, routing, Ticket
creation, Ticket Session preparation, and the Ticket reply. The trace can also include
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

Filter `POST /apis/mcp/router`, `POST /apis/mcp/issue`, and `POST /apis/mcp/ticket` spans by `superagent.caller.id` and `superagent.role`.
For a Ticket, use its Issue and SessionBinding IDs to follow role calls.
Tool attempt metrics are independent of trace sampling.

## Query process and Go runtime metrics

Set `metricsQuery.endpoint` to the full HTTP or HTTPS range query URL ending in
`/api/v1/query_range`. For OpenObserve, use
`http://127.0.0.1:15080/api/default/prometheus/api/v1/query_range`.
Keep any proxy prefix and replace `default` with your organization.
Core uses the configured path and adds the query parameters. The URL must
omit credentials, a query string, and a fragment.
Set the section at the top level of the [Core YAML](../../config.example.yaml)
used by standalone Core or saved in the [Supervisor Core slot](../api/supervisor.md#core-configuration).

Core rejects a base URL at startup; always supply the full `/api/v1/query_range` URL.
For `/apis/core/v1/telemetry/performance` query parameters, dimensions, response
units, and `409` behavior when `metricsQuery` is omitted, see the
[Core telemetry API](../api/core.md#telemetry-and-resource-associations).

Metrics are sampled with `OTEL_METRICS_EXPORTER=otlp` even when the service is
idle. Core metrics use `service_name="superagent-core"`; the independent daemon
uses `service_name="massd"` and reports its own process measurements. Use `service_instance_id` to select one deployment
instance. A restart creates a new instance ID.

In OpenObserve, use a rate window that spans multiple export intervals.

```promql
sum by (service_name, service_instance_id) (
  rate(process_cpu_time{service_name=~"massd|superagent-core"}[5m])
)
process_memory_usage{service_name=~"massd|superagent-core"}
go_goroutine_count{service_name=~"massd|superagent-core"}
```

A missing OS sample produces a gap. Use the [process collectors](../../../massd/pkg/processmetrics/)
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
Core YAML. Run `superagent serve` or `superagent core serve` with these variables.

```sh
export OTEL_METRICS_EXPORTER=otlp
export OTEL_EXPORTER_OTLP_METRICS_PROTOCOL=http/protobuf
export OTEL_EXPORTER_OTLP_METRICS_ENDPOINT=http://127.0.0.1:9090/api/v1/otlp/v1/metrics
```

Core queries these Prometheus metric names (keep histograms in classic `_count`
and `_bucket` form and export cumulative data; see
[Core telemetry API](../api/core.md#telemetry-and-resource-associations) for HTTP
chart units and query options):

| Chart | Prometheus metric |
| --- | --- |
| CPU | `process_cpu_time` |
| RSS | `process_memory_usage` |
| Goroutines | `go_goroutine_count` |
| File descriptors | `process_unix_file_descriptor_count` |
| MCP call rate / failure rate | `superagent_mcp_tool_duration_count` |
| MCP P95 | `superagent_mcp_tool_duration_bucket` |

Process charts use `service_name` and `service_instance_id`. MCP charts
select `service_name="superagent-core"` and use `superagent_role`,
`superagent_tool`, `superagent_action`, and `superagent_outcome`. If your
deployment uses a different naming convention, use collector transforms or
recording rules to expose these metric and label names.
See the [Prometheus OTLP receiver guide](https://prometheus.io/docs/guides/opentelemetry/).

## Migrate OpenObserve query configuration

The legacy `openobserve` section was replaced by `metricsQuery` and `traceQuery`, and Core rejects the legacy key at startup. See [Migrate OpenObserve query configuration](../../../docs/upgrading.md#migrate-openobserve-query-configuration) for field mappings and rollout steps.

## Enable Superagent Web telemetry

Build Superagent with `mise run superagent:build`. The browser discovers enabled
signals and posts OTLP telemetry to Core at the same origin (see
[Core telemetry API](../api/core.md#telemetry-and-resource-associations)); Core
filters browser data, tags it with `service.name=superagent-web`, and forwards
each signal using its configured OTLP exporter.

The example Collector listens on HTTP `14318` and gRPC `14317`. Upgrading from
legacy `VITE_SUPERAGENT_WEB_TELEMETRY` or `SUPERAGENT_WEB_OTLP_ENDPOINT`? See
[Upgrading MASS](../../../docs/upgrading.md#migrate-superagent-web-telemetry-environment-variables).

Open a Superagent Web view and search **Traces** for `service_name = superagent-web`.
An `observer.http` client span shares a trace ID with its Core server span; Web
uses `superagent.observer.*` attributes and records view loads (including
refreshes) in `superagent_observer_view_duration_count`:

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
Use the root of the Core YAML for both sections.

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
in Superagent Web Diagnostics and select its Trace ID to open the waterfall when
`traceQuery` is configured (see
[Core telemetry API](../api/core.md#telemetry-and-resource-associations) for HTTP
trace query behavior). Core saves trace associations when tracing is enabled and
continues reading them if export is later disabled. Singleton dispatches continue
their source trace while batches link source traces; role tools can continue a
validated source event with `triggerEventId`. Saved Trace IDs may outlive sampled
or retained spans.

## Stop the stack

```sh
docker compose -p superagent-telemetry -f superagent/telemetry/compose.yaml down
```

Compose keeps the project volume. The `--volumes` flag also removes the local
OpenObserve data for that project.

See the [OpenTelemetry OTLP exporter configuration](https://opentelemetry.io/docs/languages/sdk-configuration/otlp-exporter/)
and [OpenObserve Collector guide](https://openobserve.ai/opentelemetry/collector/)
for the transport and authentication settings.
