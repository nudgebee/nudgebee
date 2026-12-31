// Command cost-server is the nudgebee cost engine: a thin standalone HTTP service
// that computes per-cluster OpenCost allocations over UNMODIFIED upstream
// github.com/opencost/opencost (imported as a library, not forked). The nudgebee
// adapter (pkg/opencostengine) implements upstream's public interfaces so each
// cluster's Prometheus + K8s objects are reached through the relay-server, with
// pricing from the nudgebee DB — no in-cluster OpenCost exporter needed.
//
// Multitenant: one deployment serves every cluster; the cluster is selected per
// request by the X-Scope-OrgID header (= cloud_accounts.id). The api-server
// "OpenCost Spend Sync" cron is the only client, and every route but /status
// requires the platform service token (X-ACTION-TOKEN).
package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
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

	// Refuse to start without the service token: with an empty expected token
	// there is nothing to compare a caller against, and serving anyway would
	// hand every cluster's cost data and this process's memory to any pod.
	token := opencostengine.GetServiceApiServerToken()
	if token == "" {
		logger.Error("cost-server: ACTION_API_SERVER_TOKEN is not set; set it so callers can be authenticated")
		os.Exit(1)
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

	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           newHandler(token, opencostengine.AllocationHandler),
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

// serviceTokenHeader carries the shared service token. Same header the other
// platform services use.
const serviceTokenHeader = "X-ACTION-TOKEN"

// newHandler returns the server's routes behind the service-token check.
func newHandler(token string, allocation http.HandlerFunc) http.Handler {
	mux := http.NewServeMux()
	// Heap and goroutine profiles. Registered unconditionally, like
	// api-server/services does — an OOM you cannot profile is an OOM you argue
	// about instead of fix. They sit behind the service token because a dump
	// holds the process environment:
	// `kubectl port-forward`, then
	// `curl -H "X-ACTION-TOKEN: $ACTION_API_SERVER_TOKEN" -o heap.pb.gz http://localhost:9003/debug/pprof/heap`
	// and `go tool pprof heap.pb.gz`.
	registerPprof(mux)
	mux.HandleFunc("GET /allocation/compute", allocation)
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	return requireServiceToken(token, mux)
}

// requireServiceToken answers 401 to any request that does not carry the
// service token. Only /status is exempt: the kubelet probes it and it exposes
// nothing.
func requireServiceToken(token string, next http.Handler) http.Handler {
	// Constant-time compare over fixed-size SHA-256 digests. ConstantTimeCompare
	// short-circuits on a length mismatch, so comparing the raw strings would
	// leak the expected token's length.
	expected := sha256.Sum256([]byte(token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/status" {
			next.ServeHTTP(w, r)
			return
		}
		provided := sha256.Sum256([]byte(r.Header.Get(serviceTokenHeader)))
		// token == "" is checked again here so a caller that passes an empty
		// token cannot turn the check into "no header matches".
		if token == "" || subtle.ConstantTimeCompare(provided[:], expected[:]) != 1 {
			logger.Warn("cost-server: unauthorized request", "path", r.URL.Path, "method", r.Method)
			http.Error(w, "missing or invalid service token", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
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
