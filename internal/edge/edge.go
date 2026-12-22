// Package edge implements the caching reverse proxy that runs on an edge node.
package edge

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/pelinkrkmz/minicdn/internal/cache"
	"github.com/pelinkrkmz/minicdn/internal/metrics"
	"github.com/prometheus/client_golang/prometheus"
)

// Values of the X-Cache response header.
const (
	statusHit       = "HIT"
	statusMiss      = "MISS"
	statusExpired   = "EXPIRED"
	statusBypass    = "BYPASS"
	statusCoalesced = "COALESCED" // shared the origin fetch of another request
	statusStale     = "STALE"     // expired copy, served because the origin failed
)

// HealthPath is answered by the edge itself; the load balancer polls it.
const HealthPath = "/.minicdn/health"

const (
	// fetchTimeout bounds a cacheable fetch, headers and body together. Other
	// requests may be waiting for it.
	fetchTimeout = 30 * time.Second
	// retryDelay is how long stale content is served without asking the origin
	// again after a failure. It keeps responses fast and lets it recover.
	retryDelay = 5 * time.Second
)

type Config struct {
	Name           string // sent as X-Edge; empty means no header
	BehindLB       bool   // trust X-Forwarded-For, which our load balancer sets
	Origin         *url.URL
	Cache          *cache.Cache
	MaxObjectBytes int64                 // larger responses are streamed but not cached
	DefaultTTL     time.Duration         // used when the origin sends no freshness info
	StaleIfError   time.Duration         // default grace period for serving stale content
	Now            func() time.Time      // nil means time.Now
	Logger         *slog.Logger          // nil means slog.Default()
	Metrics        prometheus.Registerer // nil means metrics are not exposed
}

type Handler struct {
	cfg     Config
	proxy   *httputil.ReverseProxy
	flights flights
	metrics *instruments
}

// fetch is the state of one proxied request, shared with the proxy hooks.
type fetch struct {
	client *http.Request // as received, before rewrite
	key    string
	status string
	stale  *cache.Entry // fallback if the origin fails; may be nil
	flight *flight      // set only for the leader of a cacheable fetch

	// Set only together with flight.
	cancel  context.CancelFunc
	timeout *time.Timer
}

type fetchKey struct{}

func fetchFrom(ctx context.Context) *fetch { return ctx.Value(fetchKey{}).(*fetch) }

func New(cfg Config) *Handler {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	h := &Handler{cfg: cfg, flights: flights{cache: cfg.Cache, byKey: make(map[string]*flight)}}
	h.metrics = newInstruments(cfg.Metrics, cfg.Cache)

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: 5 * time.Second}).DialContext
	transport.DisableCompression = true // see rewrite: we want identity bodies
	transport.MaxIdleConnsPerHost = 100
	transport.ResponseHeaderTimeout = 10 * time.Second

	h.proxy = &httputil.ReverseProxy{
		Rewrite:        h.rewrite,
		ModifyResponse: h.modifyResponse,
		ErrorHandler:   h.originError,
		Transport:      originTransport{transport, h.metrics},
	}
	return h
}

func (h *Handler) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	if r.URL.Path == HealthPath {
		io.WriteString(rw, "ok\n")
		return
	}
	w := &metrics.ResponseWriter{ResponseWriter: rw}
	if h.cfg.Name != "" {
		w.Header().Set("X-Edge", h.cfg.Name)
	}
	start := time.Now()
	f := &fetch{client: r, key: cacheKey(r), status: statusBypass}

	defer func() {
		took := time.Since(start)
		h.metrics.requests.WithLabelValues(f.status, w.Code()).Inc()
		h.metrics.duration.WithLabelValues(f.status).Observe(took.Seconds())
		h.metrics.bytes.Add(float64(w.Bytes))
		h.cfg.Logger.Info("request", "method", r.Method, "path", r.URL.Path,
			"cache", f.status, "code", w.Code(), "duration", took)
	}()

	if canLookup(r) && h.serveFromCache(w, f) {
		return
	}
	if !canStore(r) {
		h.forward(w, f, r.Context())
		return
	}

	fl, leader := h.flights.join(f.key)
	if !leader {
		h.follow(w, f, fl)
		return
	}
	// Whatever happens below, never leave the followers waiting.
	defer h.flights.finish(f.key, fl, failed, nil)

	// The previous flight may have landed between our lookup and join.
	if h.serveFromCache(w, f) {
		h.flights.finish(f.key, fl, uncacheable, nil)
		return
	}

	// The fetch must survive its client: others may be waiting for the result.
	ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
	defer cancel()
	f.flight, f.cancel = fl, cancel
	f.timeout = time.AfterFunc(fetchTimeout, cancel)
	defer f.timeout.Stop()
	h.forward(w, f, ctx)
}

// serveFromCache answers from the cache if possible. If not, it records why in
// f.status and remembers a stale copy as a fallback.
func (h *Handler) serveFromCache(w http.ResponseWriter, f *fetch) bool {
	entry, res := h.cfg.Cache.Get(f.key)
	switch res {
	case cache.Hit:
		h.serveEntry(w, f, entry, statusHit)
		return true
	case cache.StaleHeld:
		h.serveEntry(w, f, entry, statusStale)
		return true
	case cache.Stale:
		f.status, f.stale = statusExpired, entry
	case cache.Expired:
		f.status = statusExpired
	default:
		// On the leader's second lookup, keep EXPIRED from the first one.
		if f.status != statusExpired {
			f.status = statusMiss
		}
	}
	return false
}

// follow waits for another request's fetch and uses its result.
func (h *Handler) follow(w http.ResponseWriter, f *fetch, fl *flight) {
	select {
	case <-fl.done:
	case <-f.client.Context().Done():
		return
	}
	switch {
	case fl.outcome == stored:
		h.serveEntry(w, f, fl.entry, statusCoalesced)
	case fl.outcome == uncacheable:
		h.forward(w, f, f.client.Context())
	case f.stale != nil:
		h.serveEntry(w, f, f.stale, statusStale)
	default:
		w.Header().Set("X-Cache", f.status)
		http.Error(w, "origin unavailable", http.StatusBadGateway)
	}
}

func (h *Handler) forward(w http.ResponseWriter, f *fetch, ctx context.Context) {
	w.Header().Set("X-Cache", f.status)
	h.proxy.ServeHTTP(w, f.client.WithContext(context.WithValue(ctx, fetchKey{}, f)))
}

// cacheKey leaves the Host out because an edge serves a single origin.
func cacheKey(r *http.Request) string {
	return r.URL.EscapedPath() + "?" + r.URL.RawQuery
}

// Purge removes every cached object whose decoded path satisfies match, with
// all its query strings, and returns how many there were.
func (h *Handler) Purge(match func(path string) bool) int {
	h.metrics.purges.Inc()
	return h.flights.purge(func(key string) bool {
		escaped, _, _ := strings.Cut(key, "?")
		path, err := url.PathUnescape(escaped)
		return err != nil || match(path)
	})
}

func (h *Handler) serveEntry(w http.ResponseWriter, f *fetch, e *cache.Entry, status string) {
	f.status = status
	for k, vs := range e.Header {
		w.Header()[k] = append([]string(nil), vs...)
	}
	age := e.InitialAge + h.cfg.Now().Sub(e.StoredAt)
	w.Header().Set("Age", strconv.Itoa(int(age/time.Second)))
	w.Header().Set("X-Cache", status)

	// ServeContent also answers HEAD, Range and conditional (304) requests.
	modified, _ := http.ParseTime(e.Header.Get("Last-Modified"))
	http.ServeContent(w, f.client, "", modified, bytes.NewReader(e.Body))
}

func (h *Handler) rewrite(pr *httputil.ProxyRequest) {
	pr.SetURL(h.cfg.Origin)

	// ReverseProxy has already dropped client-supplied X-Forwarded-* headers.
	// Only the client IP is added back: forwarding the client's Host, which is
	// not in the cache key, would open the door to cache poisoning.
	if ip, _, err := net.SplitHostPort(pr.In.RemoteAddr); err == nil {
		if prior := pr.In.Header.Get("X-Forwarded-For"); h.cfg.BehindLB && prior != "" {
			ip = prior + ", " + ip
		}
		pr.Out.Header.Set("X-Forwarded-For", ip)
	}

	if fetchFrom(pr.In.Context()).flight != nil {
		// Ask for the full, uncompressed object so that it fits every client.
		for _, name := range []string{"Accept-Encoding", "If-None-Match", "If-Modified-Since", "If-Match", "If-Unmodified-Since"} {
			pr.Out.Header.Del(name)
		}
	}
}

func (h *Handler) modifyResponse(resp *http.Response) error {
	resp.Header.Del("X-Cache") // ours are the ones that count
	resp.Header.Del("X-Edge")
	f := fetchFrom(resp.Request.Context())

	switch f.client.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
	default:
		// A successful write makes our copy outdated (RFC 9111, section 4.4).
		if resp.StatusCode >= 200 && resp.StatusCode < 400 {
			h.flights.invalidate(f.key)
		}
	}

	if f.stale != nil && isOriginFailure(resp.StatusCode) {
		return fmt.Errorf("origin returned %s", resp.Status) // see originError
	}
	if f.flight == nil {
		return nil
	}

	now := h.cfg.Now()
	ttl, age := freshness(resp, now, h.cfg.DefaultTTL)
	if ttl <= 0 || resp.ContentLength > h.cfg.MaxObjectBytes {
		h.release(f)
		return nil
	}

	// Read the whole object before answering anyone. Otherwise a slow leader
	// would slow down its followers, and a body that breaks off half-way could
	// no longer be replaced by a stale copy.
	body, err := io.ReadAll(io.LimitReader(resp.Body, h.cfg.MaxObjectBytes+1))
	if err != nil {
		return fmt.Errorf("reading origin body: %w", err)
	}
	if int64(len(body)) > h.cfg.MaxObjectBytes {
		h.release(f)
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(body), resp.Body), resp.Body}
		return nil
	}
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(body))

	header := resp.Header.Clone()
	header.Del("Content-Length") // ServeContent computes it
	expires := now.Add(ttl)
	h.flights.finish(f.key, f.flight, stored, &cache.Entry{
		Header: header, Body: body,
		StoredAt: now, InitialAge: age, ExpiresAt: expires,
		StaleUntil: expires.Add(staleGrace(header, h.cfg.StaleIfError)),
	})
	return nil
}

// release turns a shared fetch into a private one: followers go to the origin
// themselves, and the stream now lives exactly as long as its own client.
func (h *Handler) release(f *fetch) {
	h.flights.finish(f.key, f.flight, uncacheable, nil)
	f.timeout.Stop()
	context.AfterFunc(f.client.Context(), f.cancel)
}

func (h *Handler) originError(w http.ResponseWriter, r *http.Request, err error) {
	f := fetchFrom(r.Context())
	if f.client.Context().Err() == nil { // a client that left is not an error
		h.cfg.Logger.Error("origin request failed", "path", f.client.URL.Path, "err", err)
	}
	if f.stale != nil {
		if f.flight != nil {
			h.cfg.Cache.HoldOff(f.key, f.stale, h.cfg.Now().Add(retryDelay))
		}
		h.serveEntry(w, f, f.stale, statusStale)
		return
	}
	http.Error(w, "origin unavailable", http.StatusBadGateway)
}
