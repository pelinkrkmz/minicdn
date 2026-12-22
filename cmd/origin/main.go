// Command origin is a deliberately slow demo website to put behind the edge.
package main

import (
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"sync/atomic"
	"time"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:9000", "listen address")
	delay := flag.Duration("delay", 200*time.Millisecond, "artificial latency per request")
	maxAge := flag.Duration("max-age", 10*time.Second, "how long pages may be cached")
	flag.Parse()

	cacheable := fmt.Sprintf("public, max-age=%d", int(maxAge.Seconds()))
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
	mux.HandleFunc("/", page(cacheable))
	mux.HandleFunc("/bytes/{n}", func(w http.ResponseWriter, r *http.Request) {
		n, err := strconv.Atoi(r.PathValue("n"))
		if err != nil || n < 0 || n > 10_000_000 {
			http.Error(w, "size must be 0-10000000", http.StatusBadRequest)
			return
		}
		time.Sleep(*delay)
		w.Header().Set("Cache-Control", cacheable)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Write(make([]byte, n))
	})
	mux.HandleFunc("/account", page("private, no-store"))

	slog.Info("origin listening", "addr", *addr, "delay", *delay)
	if err := http.ListenAndServe(*addr, mux); err != nil {
		slog.Error("origin stopped", "err", err)
		os.Exit(1)
	}
}
