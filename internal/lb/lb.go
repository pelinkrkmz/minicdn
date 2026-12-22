// Package lb implements the load balancer in front of the edge nodes. It sends
// every path to the same edge, so each object is cached once in the cluster,
// and moves on to the next edge when one is down.
package lb

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"sync/atomic"
	"time"

	"github.com/pelinkrkmz/minicdn/internal/edge"
	"github.com/pelinkrkmz/minicdn/internal/ring"
)

type Balancer struct {
	ring      *ring.Ring
	healthy   map[string]*atomic.Bool // the map itself never changes
	transport http.RoundTripper
	proxy     *httputil.ReverseProxy
	logger    *slog.Logger
}

// New returns a balancer for the given edge addresses (host:port). Edges count
// as healthy until proven otherwise. maxConns limits the connections per edge;
// further requests queue instead of flooding it with new connections.
func New(edges []string, maxConns int, logger *slog.Logger) *Balancer {
	b := &Balancer{ring: ring.New(edges...), healthy: make(map[string]*atomic.Bool), logger: logger}
	for _, e := range edges {
		b.healthy[e] = new(atomic.Bool)
		b.healthy[e].Store(true)
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	t.DialContext = (&net.Dialer{Timeout: 2 * time.Second}).DialContext
	t.DisableCompression = true
	t.MaxConnsPerHost = maxConns
	t.MaxIdleConnsPerHost = maxConns
	t.MaxIdleConns = 0
	b.transport = t

	b.proxy = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = "edge" // replaced per attempt in RoundTrip
			// Client-supplied X-Forwarded-* headers are already gone here.
			if ip, _, err := net.SplitHostPort(pr.In.RemoteAddr); err == nil {
				pr.Out.Header.Set("X-Forwarded-For", ip)
			}
		},
		Transport: b,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() == nil {
				logger.Error("no edge could answer", "path", r.URL.Path, "err", err)
			}
			http.Error(w, "no edge available", http.StatusBadGateway)
		},
	}
	return b
}

func (b *Balancer) ServeHTTP(w http.ResponseWriter, r *http.Request) { b.proxy.ServeHTTP(w, r) }

// candidates lists the healthy edges for path in ring order, followed by the
// unhealthy ones as a last resort: the health state may be out of date.
func (b *Balancer) candidates(path string) []string {
	var up, down []string
	for _, e := range b.ring.Lookup(path) {
		if b.healthy[e].Load() {
			up = append(up, e)
		} else {
			down = append(down, e)
		}
	}
	return append(up, down...)
}

// RoundTrip implements http.RoundTripper by trying the candidates in turn.
func (b *Balancer) RoundTrip(r *http.Request) (*http.Response, error) {
	err := errors.New("no edges configured")
	// The query is left out so that all variants of a page, and writes to it,
	// meet at the same edge.
	for _, e := range b.candidates(r.URL.EscapedPath()) {
		attempt := r.Clone(r.Context())
		attempt.URL.Host, attempt.Host = e, e

		var resp *http.Response
		if resp, err = b.transport.RoundTrip(attempt); err == nil {
			return resp, nil
		}
		if r.Context().Err() != nil {
			return nil, err
		}
		if isDialError(err) {
			b.setHealthy(e, false)
		}
		if !canRetry(r, err) {
			return nil, err
		}
	}
	return nil, err
}

func isDialError(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

// canRetry reports whether another edge may get the same request. A consumed
// body cannot be sent twice. Without one, a failed dial is always safe to
// repeat; after that the edge may have acted on the request, so only reads
// are, and a timeout would most likely just repeat itself.
func canRetry(r *http.Request, err error) bool {
	if r.Body != nil && r.Body != http.NoBody {
		return false
	}
	if isDialError(err) {
		return true
	}
	var ne net.Error
	timeout := errors.As(err, &ne) && ne.Timeout()
	return !timeout && (r.Method == http.MethodGet || r.Method == http.MethodHead)
}

func (b *Balancer) setHealthy(e string, ok bool) {
	if b.healthy[e].Swap(ok) != ok {
		b.logger.Warn("edge health changed", "edge", e, "healthy", ok)
	}
}

// CheckHealth probes all edges every interval until ctx is done.
func (b *Balancer) CheckHealth(ctx context.Context, interval time.Duration) {
	// Separate connections: probes must not queue behind user traffic.
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{}}
	probe := func(e string) bool {
		resp, err := client.Get("http://" + e + edge.HealthPath)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
		return resp.StatusCode == http.StatusOK
	}
	for e := range b.healthy {
		go func() {
			tick := time.NewTicker(interval)
			defer tick.Stop()
			for {
				b.setHealthy(e, probe(e))
				select {
				case <-tick.C:
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	<-ctx.Done()
}
