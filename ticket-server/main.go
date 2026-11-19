package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"nudgebee/tickets-server/common"
	"nudgebee/tickets-server/routes"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Cyprinus12138/otelgin"
	"github.com/gin-contrib/pprof"
	"github.com/gin-gonic/gin"

	slogformatter "github.com/samber/slog-formatter"
	sloggin "github.com/samber/slog-gin"

	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	oteltrace "go.opentelemetry.io/otel/trace"
)

const (
	// No default limit otherwise, so a stalled client holds a connection forever.
	readHeaderTimeout = 10 * time.Second
	// Must stay under terminationGracePeriodSeconds (45s in the chart values).
	shutdownTimeout = 35 * time.Second
)

var errorFormatter = slogformatter.ErrorFormatter("error")
var logger = slog.New(
	traceContextHandler{
		slogformatter.NewFormatterHandler(errorFormatter)(
			slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
				Level: slog.LevelInfo,
			}),
		),
	},
)

// traceContextHandler enriches every log record whose context carries a valid
// OpenTelemetry span with trace_id / span_id, matching the field names used by
// the other services (and Loki `trace_id` queries). The slog-gin access logger
// logs with the request context, so per-request lines get trace_id for free;
// any slog.*Context(ctx, …) call does too. Records logged with a background
// context (plain slog.Info) simply carry no trace_id.
type traceContextHandler struct {
	slog.Handler
}

func (h traceContextHandler) Handle(ctx context.Context, r slog.Record) error {
	if sc := oteltrace.SpanContextFromContext(ctx); sc.IsValid() {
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

func main() {
	slog.SetDefault(logger)
	if err := common.CheckEncryptionKeys(); err != nil {
		slog.Error("main: invalid encryption key configuration", "error", err)
		os.Exit(1)
	}
	tp, mp, err := initOtel()
	if err != nil {
		slog.Error(err.Error())
		return
	}

	defer func() {
		tpSdk, ok := tp.(*sdktrace.TracerProvider)
		if ok {
			if err := tpSdk.Shutdown(context.Background()); err != nil {
				slog.Error(fmt.Sprintf("Error shutting down tracer provider: %v", err))
			}
		}
		mpSdk, ok := mp.(*sdkmetric.MeterProvider)
		if ok {
			if err := mpSdk.Shutdown(context.Background()); err != nil {
				slog.Error(fmt.Sprintf("Error shutting down meter provider: %v", err))
			}
		}
	}()
	gin.SetMode(gin.ReleaseMode)
	// Refuse to start without the service token. Running would leave a pod that
	// passes its /health probes and answers 401 to everything else, so a rolling
	// update would replace working pods with it; exiting keeps the old ones.
	if common.Config.ServiceApiServerToken == "" {
		slog.Error("main: refusing to start: ACTION_API_SERVER_TOKEN is not set")
		os.Exit(1)
	}
	router := newRouter()

	srv := &http.Server{
		Addr:              fmt.Sprintf(":%d", common.Config.Port),
		Handler:           router,
		ReadHeaderTimeout: readHeaderTimeout,
	}

	c := make(chan os.Signal, 1)
	signal.Notify(c, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-c
		slog.Info("Got SIGTERM, shutting down")
		ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		err := srv.Shutdown(ctx)
		if err != nil {
			slog.Error("Server shutdown failed:", "error", err)
		}
		slog.Info("Connections closed, shutting down server")
		os.Exit(1)
	}()

	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		slog.Error("Server listen failed:", "error", err)
	}
}

// newRouter builds the engine with every global middleware attached; main and
// the tests both use it. Gin applies middleware only to routes registered after
// Use, so the service-token check comes before pprof and the API routes:
// registered first, /debug/pprof skipped it.
func newRouter() *gin.Engine {
	router := gin.New()
	router.Use(gin.Recovery())
	// Extract the inbound W3C traceparent into the request context (server span)
	// and echo it back on the response, so ticket-server continues the caller's
	// distributed trace instead of dropping it. Runs before sloggin so the span
	// is on the request context when the access log line is emitted.
	router.Use(otelgin.Middleware(common.SERVICE_NAME))
	slogginConfig := sloggin.DefaultConfig()
	slogginConfig.WithTraceID = true
	slogginConfig.WithSpanID = true
	slogginConfig.Filters = []sloggin.Filter{sloggin.IgnorePath("/health")}
	router.Use(sloggin.NewWithConfig(logger, slogginConfig))
	router.Use(traceResponseHeaderMiddleware())
	router.Use(routes.ServiceTokenMiddleware())
	// After the token check: refuse unauthenticated calls before reading bodies.
	router.Use(routes.AccountTenantFloor())
	pprof.Register(router)
	routes.InitializeRoutes(router)
	return router
}

// traceResponseHeaderMiddleware echoes the W3C trace context back on the
// response headers so callers can correlate their request with this service's
// span. Mirrors the same middleware in api-server / llm-server / cloud-collector.
func traceResponseHeaderMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		prop := propagation.TraceContext{}
		prop.Inject(c.Request.Context(), propagation.HeaderCarrier(c.Writer.Header()))
		c.Next()
	}
}
