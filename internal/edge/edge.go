// Package edge implements the caching reverse proxy that runs on an edge node.
package edge

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"time"

	"github.com/pelinkrkmz/minicdn/internal/cache"
)

// Values of the X-Cache response header.
const (
	statusHit     = "HIT"
	statusMiss    = "MISS"
	statusExpired = "EXPIRED"
	statusBypass  = "BYPASS"
)

type Config struct {
	Origin         *url.URL
	Cache          *cache.Cache
	MaxObjectBytes int64            // larger responses are streamed but not cached
	DefaultTTL     time.Duration    // used when the origin sends no freshness info
	Now            func() time.Time // nil means time.Now
	Logger         *slog.Logger     // nil means slog.Default()
}

type Handler struct {
	cfg   Config
	proxy *httputil.ReverseProxy
}

// fetch carries per-request decisions from ServeHTTP to the proxy hooks.
type fetch struct {
	key   string
	store bool
}

type fetchKey struct{}

func New(cfg Config) *Handler {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	h := &Handler{cfg: cfg}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true // see rewrite: we want identity bodies
	transport.MaxIdleConnsPerHost = 100
	transport.ResponseHeaderTimeout = 10 * time.Second

	h.proxy = &httputil.ReverseProxy{
		Rewrite:        h.rewrite,
		ModifyResponse: h.modifyResponse,
		ErrorHandler:   h.originError,
		Transport:      transport,
	}
	return h
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	key := cacheKey(r)
	status := statusBypass

	defer func() {
		h.cfg.Logger.Info("request", "method", r.Method, "path", r.URL.Path,
			"cache", status, "duration", time.Since(start))
	}()

	if canLookup(r) {
		entry, res := h.cfg.Cache.Get(key)
		switch res {
		case cache.Hit:
			status = statusHit
			h.serveEntry(w, r, entry)
			return
		case cache.Expired:
			status = statusExpired
		default:
			status = statusMiss
		}
	}

	w.Header().Set("X-Cache", status)
	ctx := context.WithValue(r.Context(), fetchKey{}, fetch{key: key, store: canStore(r)})
	h.proxy.ServeHTTP(w, r.WithContext(ctx))
}

// cacheKey leaves the Host out because an edge serves a single origin.
func cacheKey(r *http.Request) string {
	return r.URL.EscapedPath() + "?" + r.URL.RawQuery
}

func (h *Handler) serveEntry(w http.ResponseWriter, r *http.Request, e *cache.Entry) {
	for k, vs := range e.Header {
		w.Header()[k] = append([]string(nil), vs...)
	}
	age := e.InitialAge + h.cfg.Now().Sub(e.StoredAt)
	w.Header().Set("Age", strconv.Itoa(int(age/time.Second)))
	w.Header().Set("X-Cache", statusHit)

	// ServeContent also answers HEAD, Range and conditional (304) requests.
	modified, _ := http.ParseTime(e.Header.Get("Last-Modified"))
	http.ServeContent(w, r, "", modified, bytes.NewReader(e.Body))
}

func (h *Handler) rewrite(pr *httputil.ProxyRequest) {
	pr.SetURL(h.cfg.Origin)

	// ReverseProxy has already dropped client-supplied X-Forwarded-* headers.
	// Only the client IP is added back: forwarding the client's Host, which is
	// not in the cache key, would open the door to cache poisoning.
	if ip, _, err := net.SplitHostPort(pr.In.RemoteAddr); err == nil {
		pr.Out.Header.Set("X-Forwarded-For", ip)
	}

	if f := pr.In.Context().Value(fetchKey{}).(fetch); f.store {
		// Ask for the full, uncompressed object so that it fits every client.
		for _, name := range []string{"Accept-Encoding", "If-None-Match", "If-Modified-Since", "If-Match", "If-Unmodified-Since"} {
			pr.Out.Header.Del(name)
		}
	}
}

func (h *Handler) modifyResponse(resp *http.Response) error {
	resp.Header.Del("X-Cache") // ours is the one that counts
	f := resp.Request.Context().Value(fetchKey{}).(fetch)

	switch resp.Request.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
	default:
		// A successful write makes our copy outdated (RFC 9111, section 4.4).
		if resp.StatusCode >= 200 && resp.StatusCode < 400 {
			h.cfg.Cache.Delete(f.key)
		}
	}

	if !f.store || resp.ContentLength > h.cfg.MaxObjectBytes {
		return nil
	}
	now := h.cfg.Now()
	ttl, age := freshness(resp, now, h.cfg.DefaultTTL)
	if ttl <= 0 {
		return nil
	}

	header := resp.Header.Clone()
	header.Del("Content-Length") // ServeContent computes it
	resp.Body = &recorder{
		ReadCloser: resp.Body,
		limit:      h.cfg.MaxObjectBytes,
		done: func(body []byte) {
			h.cfg.Cache.Set(f.key, &cache.Entry{
				Header: header, Body: body,
				StoredAt: now, InitialAge: age, ExpiresAt: now.Add(ttl),
			})
		},
	}
	return nil
}

func (h *Handler) originError(w http.ResponseWriter, r *http.Request, err error) {
	h.cfg.Logger.Error("origin request failed", "path", r.URL.Path, "err", err)
	http.Error(w, "origin unavailable", http.StatusBadGateway)
}

// recorder copies a body while it is streamed to the client. done runs only
// after a clean EOF, so truncated responses never reach the cache.
type recorder struct {
	io.ReadCloser
	buf   []byte
	limit int64
	done  func([]byte)
}

func (r *recorder) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if r.done == nil {
		return n, err
	}
	if int64(len(r.buf)+n) > r.limit {
		r.buf, r.done = nil, nil
		return n, err
	}
	r.buf = append(r.buf, p[:n]...)
	if err == io.EOF {
		r.done(r.buf)
		r.done = nil
	}
	return n, err
}
