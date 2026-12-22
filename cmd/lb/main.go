// Command lb runs the load balancer in front of the edge nodes.
package main

import (
	"context"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/pelinkrkmz/minicdn/internal/lb"
	"github.com/pelinkrkmz/minicdn/internal/metrics"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8000", "listen address")
	edges := flag.String("edges", "127.0.0.1:8081,127.0.0.1:8082,127.0.0.1:8083", "comma-separated edge addresses")
	maxConns := flag.Int("max-conns", 128, "maximum connections per edge")
	metricsAddr := flag.String("metrics", "", "address for Prometheus metrics (empty = disabled); keep it private")
	flag.Parse()

	nodes := strings.Split(*edges, ",")
	slices.Sort(nodes)
	nodes = slices.Compact(nodes)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	reg := metrics.NewRegistry()
	b := lb.New(nodes, *maxConns, slog.Default(), reg)
	if *metricsAddr != "" {
		go metrics.Serve(ctx, *metricsAddr, reg)
	}
	go b.CheckHealth(ctx, time.Second)

	srv := &http.Server{Addr: *addr, Handler: b, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second}
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		srv.Shutdown(shutdownCtx)
	}()
	slog.Info("load balancer listening", "addr", *addr, "edges", nodes)
	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		slog.Error("load balancer stopped", "err", err)
		os.Exit(1)
	}
	<-drained
}
