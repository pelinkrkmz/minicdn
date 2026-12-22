package edge

import (
	"net/http"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestMetrics(t *testing.T) {
	e := setup(t, respond("12345", "Cache-Control", "max-age=60"))
	e.do("GET", "/a")
	e.do("GET", "/a")
	e.do("GET", "/a")
	e.do("POST", "/b")
	e.do("GET", HealthPath) // must not be counted
	e.handler.Purge(func(string) bool { return true })

	want := `
# HELP minicdn_cache_objects Objects in the cache.
# TYPE minicdn_cache_objects gauge
minicdn_cache_objects 0
# HELP minicdn_origin_bytes_total Body bytes received from the origin.
# TYPE minicdn_origin_bytes_total counter
minicdn_origin_bytes_total 10
# HELP minicdn_origin_requests_total Requests sent to the origin; result is ok, 5xx or error.
# TYPE minicdn_origin_requests_total counter
minicdn_origin_requests_total{result="5xx"} 0
minicdn_origin_requests_total{result="error"} 0
minicdn_origin_requests_total{result="ok"} 2
# HELP minicdn_purges_total Purge operations applied, including the one at startup.
# TYPE minicdn_purges_total counter
minicdn_purges_total 1
# HELP minicdn_requests_total Client requests by X-Cache result and status code.
# TYPE minicdn_requests_total counter
minicdn_requests_total{cache="BYPASS",code="200"} 1
minicdn_requests_total{cache="COALESCED",code="200"} 0
minicdn_requests_total{cache="EXPIRED",code="200"} 0
minicdn_requests_total{cache="HIT",code="200"} 2
minicdn_requests_total{cache="MISS",code="200"} 1
minicdn_requests_total{cache="STALE",code="200"} 0
# HELP minicdn_response_bytes_total Body bytes sent to clients.
# TYPE minicdn_response_bytes_total counter
minicdn_response_bytes_total 20
`
	err := testutil.GatherAndCompare(e.reg, strings.NewReader(want),
		"minicdn_cache_objects", "minicdn_origin_bytes_total", "minicdn_origin_requests_total",
		"minicdn_purges_total", "minicdn_requests_total", "minicdn_response_bytes_total")
	if err != nil {
		t.Error(err)
	}
}

func TestMetricsCountOriginFailures(t *testing.T) {
	e := setup(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/drop" {
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(503)
	})
	e.do("GET", "/drop")
	e.do("GET", "/503")
	for _, result := range []string{"error", "5xx"} {
		if n := testutil.ToFloat64(e.handler.metrics.originRequests.WithLabelValues(result)); n != 1 {
			t.Errorf("%s = %v, want 1", result, n)
		}
	}
}
