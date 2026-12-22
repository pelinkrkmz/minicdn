package edge

import (
	"io"
	"net/http"
	"time"

	"github.com/pelinkrkmz/minicdn/internal/cache"
	"github.com/pelinkrkmz/minicdn/internal/metrics"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// instruments are the metrics of one edge. Paths are deliberately not a label:
// every distinct value creates a new time series, so visitors could exhaust
// Prometheus by requesting random URLs.
type instruments struct {
	requests       *prometheus.CounterVec
	duration       *prometheus.HistogramVec
	bytes          prometheus.Counter
	originRequests *prometheus.CounterVec
	originDuration prometheus.Histogram
	originBytes    prometheus.Counter
	purges         prometheus.Counter
}

func newInstruments(reg prometheus.Registerer, c *cache.Cache) *instruments {
	f := promauto.With(reg)
	f.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "minicdn_cache_objects", Help: "Objects in the cache.",
	}, func() float64 { n, _ := c.Usage(); return float64(n) })
	f.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "minicdn_cache_bytes", Help: "Memory accounted to cached objects.",
	}, func() float64 { _, b := c.Usage(); return float64(b) })
	f.NewCounterFunc(prometheus.CounterOpts{
		Name: "minicdn_cache_evictions_total", Help: "Objects evicted to make room for others.",
	}, func() float64 { return float64(c.Evictions()) })

	m := &instruments{
		requests: f.NewCounterVec(prometheus.CounterOpts{
			Name: "minicdn_requests_total", Help: "Client requests by X-Cache result and status code.",
		}, []string{"cache", "code"}),
		duration: f.NewHistogramVec(prometheus.HistogramOpts{
			Name: "minicdn_request_duration_seconds", Help: "Time to answer a client request completely.",
			Buckets: metrics.DurationBuckets,
		}, []string{"cache"}),
		bytes: f.NewCounter(prometheus.CounterOpts{
			Name: "minicdn_response_bytes_total", Help: "Body bytes sent to clients.",
		}),
		originRequests: f.NewCounterVec(prometheus.CounterOpts{
			Name: "minicdn_origin_requests_total", Help: "Requests sent to the origin; result is ok, 5xx or error.",
		}, []string{"result"}),
		originDuration: f.NewHistogram(prometheus.HistogramOpts{
			Name: "minicdn_origin_duration_seconds", Help: "Time until the origin's response headers arrive.",
			Buckets: metrics.DurationBuckets,
		}),
		originBytes: f.NewCounter(prometheus.CounterOpts{
			Name: "minicdn_origin_bytes_total", Help: "Body bytes received from the origin.",
		}),
		purges: f.NewCounter(prometheus.CounterOpts{
			Name: "minicdn_purges_total", Help: "Purge operations applied, including the one at startup.",
		}),
	}
	// Start the usual series at zero. rate() cannot see the first increase of a
	// series that appears with a value, so the first burst would be invisible.
	for _, status := range []string{statusHit, statusMiss, statusExpired, statusBypass, statusCoalesced, statusStale} {
		m.requests.WithLabelValues(status, "200")
	}
	for _, result := range []string{"ok", "5xx", "error"} {
		m.originRequests.WithLabelValues(result)
	}
	return m
}

// originTransport counts everything that really goes to the origin.
type originTransport struct {
	http.RoundTripper
	m *instruments
}

func (t originTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	start := time.Now()
	resp, err := t.RoundTripper.RoundTrip(r)
	if err != nil {
		t.m.originRequests.WithLabelValues("error").Inc()
		return nil, err
	}
	t.m.originDuration.Observe(time.Since(start).Seconds())
	result := "ok"
	if resp.StatusCode >= 500 {
		result = "5xx"
	}
	t.m.originRequests.WithLabelValues(result).Inc()
	// After 101 the body must stay an io.ReadWriteCloser.
	if resp.StatusCode != http.StatusSwitchingProtocols {
		resp.Body = countingBody{resp.Body, t.m.originBytes}
	}
	return resp, nil
}

type countingBody struct {
	io.ReadCloser
	total prometheus.Counter
}

func (b countingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.total.Add(float64(n))
	return n, err
}
