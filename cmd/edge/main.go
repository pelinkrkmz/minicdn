// Command edge runs one caching edge node in front of an origin.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/pelinkrkmz/minicdn/internal/cache"
	"github.com/pelinkrkmz/minicdn/internal/edge"
	"github.com/pelinkrkmz/minicdn/internal/metrics"
	"github.com/pelinkrkmz/minicdn/internal/purge"
	"github.com/redis/go-redis/v9"
)

func main() {
	if err := run(); err != nil {
		slog.Error("edge stopped", "err", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", "127.0.0.1:8080", "listen address")
	origin := flag.String("origin", "http://127.0.0.1:9000", "origin base URL")
	cacheMB := flag.Int64("cache-mb", 64, "cache size in MiB")
	objectMB := flag.Int64("max-object-mb", 8, "largest cacheable object in MiB")
	defaultTTL := flag.Duration("default-ttl", 0, "TTL when the origin sends no freshness info (0 = do not cache)")
	staleIfError := flag.Duration("stale-if-error", time.Hour, "how long expired content may be served while the origin is failing")
	name := flag.String("name", "", "node name for the X-Edge header (default: listen address)")
	behindLB := flag.Bool("behind-lb", false, "trust X-Forwarded-For; only if clients cannot reach this edge directly")
	redisAddr := flag.String("redis", "", "Redis address for cluster-wide purges (empty = disabled)")
	metricsAddr := flag.String("metrics", "", "address for Prometheus metrics (empty = disabled); keep it private")
	quiet := flag.Bool("quiet", false, "do not log every request")
	flag.Parse()
	if *quiet {
		slog.SetLogLoggerLevel(slog.LevelWarn)
	}
	if *name == "" {
		*name = *addr
	}

	u, err := url.Parse(*origin)
	if err != nil {
		return err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("-origin must be an absolute http(s) URL")
	}

	reg := metrics.NewRegistry()
	handler := edge.New(edge.Config{
		Name:           *name,
		BehindLB:       *behindLB,
		Origin:         u,
		Cache:          cache.New(*cacheMB<<20, nil),
		MaxObjectBytes: *objectMB << 20,
		DefaultTTL:     *defaultTTL,
		StaleIfError:   *staleIfError,
		Metrics:        reg,
	})
	srv := &http.Server{
		Addr:              *addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *metricsAddr != "" {
		go metrics.Serve(ctx, *metricsAddr, reg)
	}
	if *redisAddr != "" {
		rdb := redis.NewClient(&redis.Options{Addr: *redisAddr})
		defer rdb.Close()
		go purge.Subscribe(ctx, rdb, slog.Default(), func(p purge.Purge) { handler.Purge(p.Matches) })
	}

	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	slog.Info("edge listening", "addr", *addr, "origin", *origin)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	// Let requests that are already running finish.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}
