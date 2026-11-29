# E-commerce + OpenTelemetry

The same shop as `../k8secommerce`, instrumented with the OpenTelemetry Go SDK.
Use the two folders side by side to show what instrumentation adds.

| | `k8secommerce/` (before) | `ecommerce-telemetry/` (after) |
|---|---|---|
| Logs | `GET /shop` | `level=INFO msg="request completed" method=GET route=/shop status=200 duration_ms=0.41 trace_id=6e49… span_id=1ead…` |
| Request count | ✗ | `http.server.request.duration` count, per route and status code |
| Error rate | ✗ | 5xx share, per route |
| Latency | ✗ | p50 / p95 / p99 histograms, per route |
| Traces | ✗ | One trace per request with child spans (`checkout.place_order → payment.authorize`) |
| Business metrics | ✗ | logins, cart additions, orders, revenue, order size, payment latency |
| Runtime metrics | ✗ | memory, allocations, goroutines, GC |

Every change made for observability is marked `[OTel]`:

```bash
grep -n "\[OTel\]" main.go
```

## Files

| File | What it is |
|---|---|
| `telemetry.go` | All the SDK setup: resource, propagators, trace, metric and log providers, exporters, custom instruments |
| `main.go` | The app. Handlers are almost unchanged; they now add spans, attributes, metrics and structured logs |
| `loadgen.sh` | Simulated shoppers: `./loadgen.sh <url>` for one shop, `./loadgen.sh both` for both stacks |
| `Dockerfile` | Builds the app image; both stacks below use it |
| **`grafana-prometheus/`** | **Stack 1**: the app + `grafana/otel-lgtm` (Collector, Prometheus, Tempo, Loki, Grafana). Shop on **:8080** |
| `grafana-prometheus/otel-collector-config.yaml` | The OpenTelemetry Collector config (receivers → processors → exporters). Edit it, then `docker compose restart` |
| `grafana-prometheus/grafana/ecommerce-dashboard.json` | Ready-made dashboard, loaded automatically |
| **`datadog/`** | **Stack 2**: the app + the Datadog Agent, which also monitors every container on the machine. Shop on **:8081** |
| `datadog/.env.example` | Template for your Datadog API key and site. Copy to `.env` (git-ignored) |

The two stacks are independent: `docker compose up` / `down` in one folder never touches the other, and they use different ports, so both can run at once.

Requires Go 1.24+. The OpenTelemetry modules are pinned to v1.41.0 / contrib v0.66.0, the newest releases that still support Go 1.24.

## Demo 1: the "before" (no instrumentation)

```bash
cd ../k8secommerce
go run .
# second terminal:
../ecommerce-telemetry/loadgen.sh http://localhost:8080 5
```

Ask the class: *How many requests failed? Which endpoint is slowest? How long did checkout take? Which log lines belong to the same request?* The logs can't answer any of these questions.

## Demo 2: instrumented, printing to the terminal (no backend)

```bash
cd ecommerce-telemetry
go run . > telemetry.json        # stderr: readable logs, stdout: OTel JSON
./loadgen.sh http://localhost:8080 5
```

With no `OTEL_EXPORTER_OTLP_ENDPOINT` set, the app uses the stdout exporters. The terminal shows the new structured logs with `trace_id`. `telemetry.json` holds the raw spans, metrics (every 30s) and log records, which is what the SDK would send to a backend.

## Demo 3: instrumented, sending to Grafana + Prometheus

```bash
cd ecommerce-telemetry/grafana-prometheus
docker compose up --build -d          # starts the app and the observability stack
../loadgen.sh http://localhost:8080   # keep it running, Ctrl-C to stop
```

- Shop: http://localhost:8080 (user `dapo`, password `xxxxxxxxxxxxx`)
- Grafana: http://localhost:3000, open **Dashboards → E-commerce: OpenTelemetry overview**

The only difference from Demo 2 is one environment variable: `OTEL_EXPORTER_OTLP_ENDPOINT=http://observability:4318` (set in `docker-compose.yaml`). Switching to Jaeger, Datadog, Honeycomb, etc. means changing that variable, not the code.

To run the app yourself with `go run` instead: `docker compose up -d observability` (in `grafana-prometheus/`), then from the app folder `OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318 go run .`

Stop the stack: `docker compose down` (in `grafana-prometheus/`).

### What to show in Grafana

1. **RED row**: request rate, error rate and latency (p50/p95/p99), broken down by `http_route`. These come from `otelhttp.NewHandler`; the handlers have no metrics code for them.
2. **Latency percentiles**: p50 stays low but p99 jumps. About 1 in 20 payment calls is slow on purpose. Averages hide this; histograms show it.
3. **Error rate by route**: only `/checkout` produces 5xx errors (the fake payment gateway declines about 10% of payments, set with `PAYMENT_FAILURE_RATE`). 4xx errors (bad logins, 404s, invalid products) show separately.
4. **Business row**: orders, revenue, logins, popular products. HTTP metrics can't tell you any of this; it needs custom instruments (`telemetry.go`).
5. **Logs → traces**: in *Warnings and errors*, open a `checkout failed` line, copy its `trace_id`, and search it in **Explore → Tempo**. The trace shows `POST /checkout → checkout.place_order → payment.authorize` with the error and its duration.
6. **Failed traces table**: click a trace ID to see the waterfall. In Explore you can also try this TraceQL query: `{ name = "payment.authorize" && duration > 1s }`

### Handy PromQL (Explore → Prometheus)

```promql
# request rate per route
sum by (http_route) (rate(http_server_request_duration_seconds_count{service_name="ecommerce"}[1m]))

# error rate %
100 * sum(rate(http_server_request_duration_seconds_count{service_name="ecommerce", http_response_status_code=~"5.."}[1m]))
    / sum(rate(http_server_request_duration_seconds_count{service_name="ecommerce"}[1m]))

# p95 latency per route
histogram_quantile(0.95, sum by (le, http_route) (rate(http_server_request_duration_seconds_bucket{service_name="ecommerce"}[1m])))
```

OpenTelemetry metric names use dots (`http.server.request.duration`, unit `s`). Prometheus converts them to `http_server_request_duration_seconds`.

## Demo 4: the same app, sending to Datadog

```bash
cd ecommerce-telemetry/datadog
cp .env.example .env                  # paste your DD_API_KEY, set DD_SITE (e.g. datadoghq.eu)
docker compose up --build -d
../loadgen.sh http://localhost:8081   # keep it running, Ctrl-C to stop
docker compose down                   # when finished
```

The app is unchanged. The only difference from Demo 3 is `OTEL_EXPORTER_OTLP_ENDPOINT=http://datadog-agent:4318`: the app now sends OpenTelemetry data to the Datadog Agent instead of a Collector. That is "instrument once, send anywhere".

The Agent also watches the Docker engine, so it monitors **every container on this machine** (including the Grafana stack if it is running) without any code: CPU, memory, network, disk and container logs.

What to show in Datadog (data appears 1–2 minutes after traffic starts):

| Datadog page | What you see |
|---|---|
| **APM → Services → ecommerce** | Request rate, errors and latency per endpoint |
| **APM → Traces** | The `POST /checkout → checkout.place_order → payment.authorize` waterfall |
| **Logs** | App logs (linked to their traces) plus the logs of every other container |
| **Metrics → Explorer** | `ecommerce.orders`, `http.server.request.duration`, … |
| **Infrastructure → Containers** | Every running container: CPU, memory, network |
| **Infrastructure → Host Map** | This WSL machine (`wsl-devscale`) |

### Both stacks at once

Start both stacks (`docker compose up -d` in `grafana-prometheus/` and in `datadog/`), then send traffic to both shops with one command:

```bash
./loadgen.sh both     # lines are labelled [grafana] or [datadog]; Ctrl-C stops both
```

Check the Agent itself: `docker compose exec datadog-agent agent status` (look for `OTLP … Collector status: Running`).

## Configuration

| Variable | Default | Purpose |
|---|---|---|
| `OTEL_EXPORTER_OTLP_ENDPOINT` | unset (console) | Where to send OTLP/HTTP, e.g. `http://localhost:4318` |
| `OTEL_SERVICE_NAME` | `ecommerce` | Service name on all telemetry |
| `OTEL_RESOURCE_ATTRIBUTES` | | Extra resource attributes, e.g. `team=shop,region=eu` |
| `OTEL_METRIC_EXPORT_INTERVAL` | 10000 (OTLP) / 30000 (console) | Milliseconds between metric exports |
| `PAYMENT_FAILURE_RATE` | `0.1` | Share of checkouts the fake gateway declines; set `0` for a clean run |

The app's own settings (`PORT`, `APP_USERNAME`, `STORE_NAME`, …) are the same as in `k8secommerce`.
