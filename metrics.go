package main

import (
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/VictoriaMetrics/metrics"
)

// serveMetrics serves the robot process's Go runtime and process metrics
// (memory, goroutines, GC, CPU, open files, start time) at /metrics on
// METRICS_LISTEN, e.g. 127.0.0.1:9101, for VictoriaMetrics to scrape. The pool
// readings themselves reach VictoriaMetrics through the recorder service.
//
// Only for `gorai-pool run` with METRICS_LISTEN set. A failure to listen is
// logged, never fatal: the robot drives the pump either way.
func serveMetrics() {
	addr := os.Getenv("METRICS_LISTEN")
	if addr == "" || len(os.Args) < 2 || os.Args[1] != "run" {
		return
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		metrics.WritePrometheus(w, true)
	})
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil {
			slog.Warn("metrics endpoint not available", "listen", addr, "error", err)
		}
	}()
}
