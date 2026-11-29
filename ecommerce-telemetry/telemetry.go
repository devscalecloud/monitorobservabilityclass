package main

// ---------------------------------------------------------------------------
// telemetry.go: all the OpenTelemetry SDK wiring lives in this file.
//
// OpenTelemetry has three "signals", and we set up a provider for each:
//
//   TRACES  -> TracerProvider  : what happened during one request, step by step
//   METRICS -> MeterProvider   : numbers over time (request count, latency, errors)
//   LOGS    -> LoggerProvider  : our log lines, now tagged with trace_id/span_id
//
// Where the data goes is decided by environment variables:
//
//   OTEL_EXPORTER_OTLP_ENDPOINT unset -> print everything to the terminal (console)
//   OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318 -> send OTLP to a collector
//                                (Grafana LGTM, Jaeger, Datadog, Honeycomb, ...)
//
// The application code never changes when you switch backends. That is the
// main promise of OpenTelemetry: instrument once, send anywhere.
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/contrib/instrumentation/runtime"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/exporters/stdout/stdoutlog"
	"go.opentelemetry.io/otel/exporters/stdout/stdoutmetric"
	"go.opentelemetry.io/otel/exporters/stdout/stdouttrace"
	"go.opentelemetry.io/otel/log/global"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.39.0"
	"go.opentelemetry.io/otel/trace"
)

const (
	serviceName    = "ecommerce"
	serviceVersion = "1.0.0"
	// The name every tracer, meter and logger in this app reports as its
	// "instrumentation scope", so you can tell our telemetry from library telemetry.
	scopeName = "ecommercetelemetry"
)

// Telemetry holds the tracer, logger and custom business metrics the handlers use.
type Telemetry struct {
	tracer trace.Tracer

	// Business metrics: things HTTP instrumentation alone cannot tell you.
	loginAttempts   metric.Int64Counter     // ecommerce.login.attempts{login.result}
	cartAdditions   metric.Int64Counter     // ecommerce.cart.additions{product.name}
	orders          metric.Int64Counter     // ecommerce.orders{order.status}
	orderValue      metric.Float64Histogram // ecommerce.order.value (USD)
	orderItems      metric.Int64Histogram   // ecommerce.order.items
	paymentDuration metric.Float64Histogram // ecommerce.payment.duration{payment.result}

	shutdown func(context.Context) error
}

// setupTelemetry creates the three providers, registers them globally and
// returns a shutdown function that flushes anything still buffered.
func setupTelemetry(ctx context.Context, cfg Config) (*Telemetry, error) {
	var shutdownFuncs []func(context.Context) error
	shutdown := func(ctx context.Context) error {
		var errs []error
		for _, fn := range shutdownFuncs {
			errs = append(errs, fn(ctx))
		}
		return errors.Join(errs...)
	}

	// 1. RESOURCE: who is sending this telemetry. These attributes are stamped
	//    on every span, metric and log, so you can filter by service, version,
	//    environment or host in your backend.
	res, err := resource.New(ctx,
		resource.WithSchemaURL(semconv.SchemaURL),
		resource.WithAttributes(
			semconv.ServiceName(serviceName),
			semconv.ServiceVersion(serviceVersion),
			semconv.DeploymentEnvironmentName(cfg.AppEnv),
		),
		resource.WithFromEnv(), // OTEL_SERVICE_NAME / OTEL_RESOURCE_ATTRIBUTES override the above
		resource.WithHost(),
		resource.WithProcessRuntimeName(),
		resource.WithProcessRuntimeVersion(),
		resource.WithTelemetrySDK(),
	)
	if err != nil {
		return nil, fmt.Errorf("resource: %w", err)
	}

	useOTLP := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != ""

	// 2. PROPAGATION: how trace context travels between services in HTTP
	//    headers (W3C `traceparent`). Needed as soon as you have >1 service.
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{}, propagation.Baggage{},
	))

	// 3. TRACES
	var spanExporter sdktrace.SpanExporter
	if useOTLP {
		spanExporter, err = otlptracehttp.New(ctx) // reads OTEL_EXPORTER_OTLP_* env vars
	} else {
		spanExporter, err = stdouttrace.New(stdouttrace.WithPrettyPrint())
	}
	if err != nil {
		return nil, fmt.Errorf("trace exporter: %w", err)
	}
	tracerProvider := sdktrace.NewTracerProvider(
		sdktrace.WithResource(res),
		sdktrace.WithBatcher(spanExporter), // batch spans in memory, export in the background
	)
	otel.SetTracerProvider(tracerProvider)
	shutdownFuncs = append(shutdownFuncs, tracerProvider.Shutdown)

	// 4. METRICS
	var metricExporter sdkmetric.Exporter
	interval := 10 * time.Second
	if useOTLP {
		metricExporter, err = otlpmetrichttp.New(ctx)
	} else {
		metricExporter, err = stdoutmetric.New(stdoutmetric.WithPrettyPrint())
		interval = 30 * time.Second // the console dump is large; print it less often
	}
	if err != nil {
		return nil, shutdownAfter(ctx, shutdown, fmt.Errorf("metric exporter: %w", err))
	}
	var readerOpts []sdkmetric.PeriodicReaderOption
	if os.Getenv("OTEL_METRIC_EXPORT_INTERVAL") == "" { // the SDK default is 60s: too slow for a demo
		readerOpts = append(readerOpts, sdkmetric.WithInterval(interval))
	}
	meterProvider := sdkmetric.NewMeterProvider(
		sdkmetric.WithResource(res),
		sdkmetric.WithReader(sdkmetric.NewPeriodicReader(metricExporter, readerOpts...)),
	)
	otel.SetMeterProvider(meterProvider)
	shutdownFuncs = append(shutdownFuncs, meterProvider.Shutdown)

	// Go runtime metrics for free: memory, goroutines, GC, CPU.
	if err := runtime.Start(runtime.WithMinimumReadMemStatsInterval(time.Second)); err != nil {
		return nil, shutdownAfter(ctx, shutdown, fmt.Errorf("runtime metrics: %w", err))
	}

	// 5. LOGS
	var logExporter sdklog.Exporter
	if useOTLP {
		logExporter, err = otlploghttp.New(ctx)
	} else {
		logExporter, err = stdoutlog.New(stdoutlog.WithPrettyPrint())
	}
	if err != nil {
		return nil, shutdownAfter(ctx, shutdown, fmt.Errorf("log exporter: %w", err))
	}
	loggerProvider := sdklog.NewLoggerProvider(
		sdklog.WithResource(res),
		sdklog.WithProcessor(sdklog.NewBatchProcessor(logExporter)),
	)
	global.SetLoggerProvider(loggerProvider)
	shutdownFuncs = append(shutdownFuncs, loggerProvider.Shutdown)

	// Every slog call now goes to two places:
	//   - the terminal, as readable text with trace_id/span_id added
	//   - OpenTelemetry, as a log record linked to the active trace
	slog.SetDefault(slog.New(fanoutHandler{
		traceContextHandler{slog.NewTextHandler(os.Stderr, nil)},
		otelslog.NewHandler(scopeName, otelslog.WithLoggerProvider(loggerProvider)),
	}))

	// 6. INSTRUMENTS: the tracer and custom metrics the handlers record into.
	tel := &Telemetry{tracer: tracerProvider.Tracer(scopeName), shutdown: shutdown}
	meter := meterProvider.Meter(scopeName)

	tel.loginAttempts, err = meter.Int64Counter("ecommerce.login.attempts",
		metric.WithDescription("Login attempts, by result (success or failure)."),
		metric.WithUnit("{attempt}"))
	if err != nil {
		return nil, shutdownAfter(ctx, shutdown, err)
	}
	tel.cartAdditions, err = meter.Int64Counter("ecommerce.cart.additions",
		metric.WithDescription("Products added to a cart, by product."),
		metric.WithUnit("{item}"))
	if err != nil {
		return nil, shutdownAfter(ctx, shutdown, err)
	}
	tel.orders, err = meter.Int64Counter("ecommerce.orders",
		metric.WithDescription("Checkout attempts, by outcome (placed or payment_failed)."),
		metric.WithUnit("{order}"))
	if err != nil {
		return nil, shutdownAfter(ctx, shutdown, err)
	}
	tel.orderValue, err = meter.Float64Histogram("ecommerce.order.value",
		metric.WithDescription("Value of placed orders."),
		metric.WithUnit("USD"),
		metric.WithExplicitBucketBoundaries(10, 25, 50, 100, 200, 350, 500, 1000, 2500))
	if err != nil {
		return nil, shutdownAfter(ctx, shutdown, err)
	}
	tel.orderItems, err = meter.Int64Histogram("ecommerce.order.items",
		metric.WithDescription("Number of items in placed orders."),
		metric.WithUnit("{item}"),
		metric.WithExplicitBucketBoundaries(1, 2, 3, 5, 8, 13, 21))
	if err != nil {
		return nil, shutdownAfter(ctx, shutdown, err)
	}
	tel.paymentDuration, err = meter.Float64Histogram("ecommerce.payment.duration",
		metric.WithDescription("Time taken by the (simulated) payment gateway."),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(0.05, 0.1, 0.2, 0.3, 0.5, 0.75, 1, 1.5, 2, 3))
	if err != nil {
		return nil, shutdownAfter(ctx, shutdown, err)
	}

	if useOTLP {
		slog.Info("telemetry exporting via OTLP", "endpoint", os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
	} else {
		slog.Info("telemetry exporting to the console (set OTEL_EXPORTER_OTLP_ENDPOINT to send it to a collector)")
	}
	return tel, nil
}

func shutdownAfter(ctx context.Context, shutdown func(context.Context) error, err error) error {
	return errors.Join(err, shutdown(ctx))
}

// ---------------------------------------------------------------------------
// slog helpers
// ---------------------------------------------------------------------------

// traceContextHandler adds trace_id and span_id to terminal log lines, so you
// can copy an ID from a log line and look the whole request up in your
// tracing backend.
type traceContextHandler struct{ slog.Handler }

func (h traceContextHandler) Handle(ctx context.Context, r slog.Record) error {
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		r.AddAttrs(
			slog.String("trace_id", sc.TraceID().String()),
			slog.String("span_id", sc.SpanID().String()),
		)
	}
	return h.Handler.Handle(ctx, r)
}

func (h traceContextHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return traceContextHandler{h.Handler.WithAttrs(attrs)}
}

func (h traceContextHandler) WithGroup(name string) slog.Handler {
	return traceContextHandler{h.Handler.WithGroup(name)}
}

// fanoutHandler sends each log record to several handlers.
type fanoutHandler []slog.Handler

func (f fanoutHandler) Enabled(ctx context.Context, level slog.Level) bool {
	for _, h := range f {
		if h.Enabled(ctx, level) {
			return true
		}
	}
	return false
}

func (f fanoutHandler) Handle(ctx context.Context, r slog.Record) error {
	var errs []error
	for _, h := range f {
		if h.Enabled(ctx, r.Level) {
			errs = append(errs, h.Handle(ctx, r.Clone()))
		}
	}
	return errors.Join(errs...)
}

func (f fanoutHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	out := make(fanoutHandler, len(f))
	for i, h := range f {
		out[i] = h.WithAttrs(attrs)
	}
	return out
}

func (f fanoutHandler) WithGroup(name string) slog.Handler {
	out := make(fanoutHandler, len(f))
	for i, h := range f {
		out[i] = h.WithGroup(name)
	}
	return out
}
