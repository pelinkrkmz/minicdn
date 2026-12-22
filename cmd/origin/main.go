// Command origin is a deliberately slow demo website to put behind the edge.
package main

import (
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sync/atomic"
	"time"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:9000", "listen address")
	delay := flag.Duration("delay", 200*time.Millisecond, "artificial latency per request")
	flag.Parse()

	var count atomic.Int64
	page := func(cacheControl string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			n := count.Add(1)
			slog.Info("origin request", "n", n, "method", r.Method, "path", r.URL.Path)
			time.Sleep(*delay)
			w.Header().Set("Cache-Control", cacheControl)
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			fmt.Fprintf(w, "origin response #%d for %s\n", n, r.URL.Path)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", page("public, max-age=10"))
	mux.HandleFunc("/account", page("private, no-store"))

	slog.Info("origin listening", "addr", *addr, "delay", *delay)
	if err := http.ListenAndServe(*addr, mux); err != nil {
		slog.Error("origin stopped", "err", err)
		os.Exit(1)
	}
}
