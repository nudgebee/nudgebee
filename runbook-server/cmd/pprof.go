package main

import (
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"strings"
	"time"
)

// startPprofServer serves net/http/pprof on addr, so a memory profile of this
// process can be taken while it is near its limit (the k8s.profile task and the
// "Capture a Memory Profile When a Pod Nears Its Limit" template). It is a
// listener of its own because the API port puts every route behind the service
// token, and the profiler scrapes without one. "off" (or empty) disables it:
// an empty environment variable falls back to the default, so "off" is the
// value an operator can actually set.
//
// A failure to listen is logged, not fatal: losing the profiler must not take
// the workflow server down with it.
func startPprofServer(addr string) {
	if addr == "" || strings.EqualFold(addr, "off") {
		slog.Info("pprof server disabled")
		return
	}
	if host, _, err := net.SplitHostPort(addr); err != nil || !isLoopback(host) {
		slog.Warn("pprof is served beyond loopback: any pod that can reach this address can read the heap",
			"address", addr)
	}
	srv := &http.Server{Addr: addr, Handler: pprofMux(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		slog.Info("pprof server listening", "address", addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("pprof server stopped", "address", addr, "error", err)
		}
	}()
}

// pprofMux attaches net/http/pprof to a mux of its own. The package registers on
// http.DefaultServeMux in init(), which nothing here serves; Index covers
// /heap, /goroutine, /allocs and the rest, and the other four are the handlers
// Index cannot serve itself.
func pprofMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	return mux
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
