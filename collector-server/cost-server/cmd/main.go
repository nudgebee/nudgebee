// Command cost-server is the nudgebee cost engine: a thin standalone HTTP service
// that computes per-cluster OpenCost allocations over UNMODIFIED upstream
// github.com/opencost/opencost (imported as a library, not forked). The nudgebee
// adapter (pkg/opencostengine) implements upstream's public interfaces so each
// cluster's Prometheus + K8s objects are reached through the relay-server, with
// pricing from the nudgebee DB — no in-cluster OpenCost exporter needed.
//
// Multitenant: one deployment serves every cluster; the cluster is selected per
// request by the X-Scope-OrgID header (= cloud_accounts.id). The api-server
// "OpenCost Spend Sync" cron is the only client.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"syscall"
	"time"

	"nudgebee/cost-server/pkg/opencostengine"
)

var logger = slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

func main() {
	// Route stdlib log (and libraries using it, e.g. OpenCost) through the JSON
	// stdout logger instead of the default stderr.
	slog.SetDefault(logger)

	port := os.Getenv("PORT")
	if port == "" {
		port = "9003"
	}

	// Stop early on a configuration error (e.g. NUDGEBEE_DB unset). The DB itself
	// is opened lazily (see NewDB) — an unreachable metastore surfaces on the first
	// allocation request, not at boot — so a brief DB blip won't crash-loop the pod.
	if err := opencostengine.Init(); err != nil {
		logger.Error("cost-server: engine init failed", "error", err)
		os.Exit(1)
	}

	// Start the in-process Prometheus shim that OpenCost is pointed at (see
	// opencostengine.engine.go). By default it proxies to relay-server's
	// /prometheus-v2 passthrough; with observability-backed metrics enabled it
	// answers instant and range queries from services-server instead.
	shim, err := opencostengine.NewPrometheusShim()
	if err != nil {
		logger.Error("cost-server: prometheus shim init failed", "error", err)
		os.Exit(1)
	}
	shimAddr := opencostengine.GetPrometheusShimAddr()
	shimSrv := &http.Server{
		Addr:              shimAddr,
		Handler:           shim.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		// Evicted engines cannot close their Prometheus client, so its idle
		// connections are closed from this end.
		IdleTimeout: 2 * time.Minute,
	}
	go func() {
		logger.Info("cost-server prometheus shim listening", "addr", shimAddr)
		if err := shimSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("cost-server: prometheus shim listen failed", "error", err)
			os.Exit(1)
		}
	}()

	mux := http.NewServeMux()
	// Heap and goroutine profiles. Registered unconditionally, like
	// api-server/services does — this is a ClusterIP service with no ingress, and
	// an OOM you cannot profile is an OOM you argue about instead of fix.
	// `kubectl port-forward` then `go tool pprof http://:9003/debug/pprof/heap`.
	registerPprof(mux)
	mux.HandleFunc("GET /allocation/compute", opencostengine.AllocationHandler)
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		logger.Info("cost-server listening", "port", port)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("cost-server: listen failed", "error", err)
			os.Exit(1)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop

	logger.Info("cost-server shutting down")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		logger.Error("cost-server: graceful shutdown failed", "error", err)
	}
	if err := shimSrv.Shutdown(ctx); err != nil {
		logger.Error("cost-server: prometheus shim shutdown failed", "error", err)
	}
}

// registerPprof wires net/http/pprof onto our own mux.
//
// The package registers itself on http.DefaultServeMux in init(), which this
// server does not use, so the handlers have to be attached by hand. Index
// covers /debug/pprof/heap, /goroutine, /allocs and the rest; the four named
// below are the ones Index cannot serve itself.
func registerPprof(mux *http.ServeMux) {
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
}
