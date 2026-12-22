package edge

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pelinkrkmz/minicdn/internal/cache"
	"github.com/prometheus/client_golang/prometheus"
)

type env struct {
	t    *testing.T
	url  string
	hits atomic.Int64
	now  time.Time

	handler *Handler
	reg     *prometheus.Registry
}

func setup(t *testing.T, origin http.HandlerFunc) *env {
	t.Helper()
	e := &env{t: t, now: time.Now(), reg: prometheus.NewRegistry()}
	o := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.hits.Add(1)
		origin(w, r)
	}))
	t.Cleanup(o.Close)
	u, _ := url.Parse(o.URL)
	clock := func() time.Time { return e.now }
	e.handler = New(Config{
		Origin: u, Cache: cache.New(1<<20, clock), MaxObjectBytes: 1000,
		Now: clock, Logger: slog.New(slog.DiscardHandler), Metrics: e.reg,
	})
	s := httptest.NewServer(e.handler)
	t.Cleanup(s.Close)
	e.url = s.URL
	return e
}

func (e *env) do(method, path string, headers ...string) (*http.Response, string) {
	e.t.Helper()
	req, err := http.NewRequest(method, e.url+path, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp, string(body)
}

func (e *env) want(resp *http.Response, xcache string, originHits int64) {
	e.t.Helper()
	if got := resp.Header.Get("X-Cache"); got != xcache {
		e.t.Errorf("X-Cache = %q, want %q", got, xcache)
	}
	if got := e.hits.Load(); got != originHits {
		e.t.Errorf("origin hits = %d, want %d", got, originHits)
	}
}

func respond(body string, headers ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		for i := 0; i < len(headers); i += 2 {
			w.Header().Add(headers[i], headers[i+1])
		}
		io.WriteString(w, body)
	}
}

func TestMissHitExpired(t *testing.T) {
	e := setup(t, respond("hello", "Cache-Control", "max-age=10"))
	resp, _ := e.do("GET", "/a")
	e.want(resp, "MISS", 1)

	e.now = e.now.Add(4 * time.Second)
	resp, body := e.do("GET", "/a")
	e.want(resp, "HIT", 1)
	if body != "hello" || resp.Header.Get("Age") != "4" {
		t.Errorf("body %q, Age %q", body, resp.Header.Get("Age"))
	}

	e.now = e.now.Add(6 * time.Second)
	resp, _ = e.do("GET", "/a")
	e.want(resp, "EXPIRED", 2)
}

func TestQueryIsPartOfKey(t *testing.T) {
	e := setup(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=10")
		io.WriteString(w, r.URL.RawQuery)
	})
	e.do("GET", "/a?v=1")
	resp, body := e.do("GET", "/a?v=2")
	e.want(resp, "MISS", 2)
	if body != "v=2" {
		t.Errorf("body = %q", body)
	}
}

func TestResponsesThatMustNotBeStored(t *testing.T) {
	cases := map[string][]string{
		"no freshness info": {},
		"no-store":          {"Cache-Control", "no-store, max-age=60"},
		"private":           {"Cache-Control", "Private, max-age=60"},
		"no-cache":          {"Cache-Control", "max-age=60", "Cache-Control", "no-cache"},
		"s-maxage wins":     {"Cache-Control", "max-age=60, s-maxage=0"},
		"malformed max-age": {"Cache-Control", "max-age=abc"},
		"already old":       {"Cache-Control", "max-age=60", "Age", "60"},
		"set-cookie":        {"Cache-Control", "max-age=60", "Set-Cookie", "session=1"},
		"vary":              {"Cache-Control", "max-age=60", "Vary", "Accept-Encoding, Cookie"},
		"invalid expires":   {"Expires", "0"},
	}
	for name, headers := range cases {
		t.Run(name, func(t *testing.T) {
			e := setup(t, respond("x", headers...))
			e.do("GET", "/a")
			resp, _ := e.do("GET", "/a")
			e.want(resp, "MISS", 2)
		})
	}
}

func TestExpiresHeader(t *testing.T) {
	now := time.Now().UTC()
	e := setup(t, respond("x", "Date", now.Format(http.TimeFormat),
		"Expires", now.Add(time.Minute).Format(http.TimeFormat)))
	e.do("GET", "/a")
	resp, _ := e.do("GET", "/a")
	e.want(resp, "HIT", 1)
}

func TestAuthorizedRequestsBypass(t *testing.T) {
	e := setup(t, respond("secret", "Cache-Control", "max-age=60"))
	resp, _ := e.do("GET", "/a", "Authorization", "Bearer test")
	e.want(resp, "BYPASS", 1)
	resp, _ = e.do("GET", "/a")
	e.want(resp, "MISS", 2)
}

func TestOversizedBodyIsStreamedNotStored(t *testing.T) {
	big := strings.Repeat("x", 5000)
	e := setup(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=60")
		io.WriteString(w, big[:2500])
		w.(http.Flusher).Flush() // chunked: size unknown up front
		io.WriteString(w, big[2500:])
	})
	if _, body := e.do("GET", "/a"); body != big {
		t.Fatalf("got %d bytes", len(body))
	}
	resp, _ := e.do("GET", "/a")
	e.want(resp, "MISS", 2)
}

func TestTruncatedBodyIsNotStored(t *testing.T) {
	var broken atomic.Bool
	broken.Store(true)
	e := setup(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=60")
		if broken.Load() {
			w.Header().Set("Content-Length", "100") // promises more than it sends
		}
		io.WriteString(w, "partial")
	})
	resp, _ := e.do("GET", "/a")
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("truncated origin response: status %d, want 502", resp.StatusCode)
	}
	broken.Store(false)
	resp, _ = e.do("GET", "/a")
	e.want(resp, "MISS", 2)
}

func TestHitAnswersHeadRangeAndConditional(t *testing.T) {
	e := setup(t, respond("0123456789", "Cache-Control", "max-age=60", "ETag", `"v1"`))
	e.do("GET", "/a")

	resp, body := e.do("GET", "/a", "Range", "bytes=2-4")
	e.want(resp, "HIT", 1)
	if resp.StatusCode != 206 || body != "234" {
		t.Errorf("range: %d %q", resp.StatusCode, body)
	}
	resp, _ = e.do("GET", "/a", "If-None-Match", `"v1"`)
	e.want(resp, "HIT", 1)
	if resp.StatusCode != 304 {
		t.Errorf("conditional: %d", resp.StatusCode)
	}
	resp, body = e.do("HEAD", "/a")
	e.want(resp, "HIT", 1)
	if body != "" || resp.ContentLength != 10 {
		t.Errorf("head: %q, length %d", body, resp.ContentLength)
	}
}

func TestHeadAndRangeMissesDoNotFillCache(t *testing.T) {
	e := setup(t, respond("0123456789", "Cache-Control", "max-age=60"))
	e.do("HEAD", "/a")
	e.do("GET", "/a", "Range", "bytes=0-1")
	resp, body := e.do("GET", "/a")
	e.want(resp, "MISS", 3)
	if body != "0123456789" {
		t.Errorf("body = %q", body)
	}
}

func TestSuccessfulWriteInvalidates(t *testing.T) {
	e := setup(t, respond("x", "Cache-Control", "max-age=60"))
	e.do("GET", "/a")
	resp, _ := e.do("POST", "/a")
	e.want(resp, "BYPASS", 2)
	resp, _ = e.do("GET", "/a")
	e.want(resp, "MISS", 3)
}

func TestClientCannotInjectForwardedHost(t *testing.T) {
	e := setup(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=60")
		io.WriteString(w, r.Header.Get("X-Forwarded-Host")+r.Header.Get("Forwarded"))
	})
	if _, body := e.do("GET", "/a", "X-Forwarded-Host", "evil.test", "Forwarded", "host=evil.test"); body != "" {
		t.Errorf("origin saw client-controlled value %q", body)
	}
}

func TestOriginDown(t *testing.T) {
	u, _ := url.Parse("http://127.0.0.1:1")
	h := New(Config{Origin: u, Cache: cache.New(1000, nil), Logger: slog.New(slog.DiscardHandler)})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/a", nil))
	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", rec.Code)
	}
}
