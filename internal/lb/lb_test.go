package lb

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

type cluster struct {
	t       *testing.T
	servers map[string]*httptest.Server // by address
	b       *Balancer
	url     string
}

func newCluster(t *testing.T, n int, h http.HandlerFunc) *cluster {
	c := &cluster{t: t, servers: map[string]*httptest.Server{}}
	var addrs []string
	for range n {
		var s *httptest.Server
		s = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Edge", s.Listener.Addr().String())
			h(w, r)
		}))
		t.Cleanup(s.Close)
		c.servers[s.Listener.Addr().String()] = s
		addrs = append(addrs, s.Listener.Addr().String())
	}
	c.b = New(addrs, 10, slog.New(slog.DiscardHandler), nil)
	front := httptest.NewServer(c.b)
	t.Cleanup(front.Close)
	c.url = front.URL
	return c
}

func (c *cluster) do(method, path, body string) (edge string, status int, text string) {
	c.t.Helper()
	req, _ := http.NewRequest(method, c.url+path, strings.NewReader(body))
	req.Header.Set("X-Forwarded-For", "6.6.6.6")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.Header.Get("X-Edge"), resp.StatusCode, string(b)
}

func ok(w http.ResponseWriter, r *http.Request) { io.WriteString(w, r.Header.Get("X-Forwarded-For")) }

func TestSamePathSameEdge(t *testing.T) {
	c := newCluster(t, 3, ok)
	used := map[string]bool{}
	for i := range 50 {
		path := fmt.Sprintf("/p%d", i)
		e, _, _ := c.do("GET", path, "")
		used[e] = true
		if e2, _, _ := c.do("GET", path+"?v=2", ""); e2 != e {
			t.Errorf("%s: query changed the edge", path)
		}
		if e2, _, _ := c.do("POST", path, "data"); e2 != e {
			t.Errorf("%s: POST went to another edge", path)
		}
	}
	if len(used) != 3 {
		t.Errorf("only %d of 3 edges used", len(used))
	}
}

func TestFailoverAndRecovery(t *testing.T) {
	c := newCluster(t, 3, ok)
	owner, _, _ := c.do("GET", "/x", "")
	c.servers[owner].Close()

	next, status, _ := c.do("GET", "/x", "")
	if status != 200 || next == owner {
		t.Fatalf("after failure: status %d from %s", status, next)
	}
	if c.b.healthy[owner].Load() {
		t.Error("dead edge still marked healthy")
	}
	if n := testutil.ToFloat64(c.b.up.WithLabelValues(owner)); n != 0 {
		t.Errorf("up metric of the dead edge = %v", n)
	}
	if n := testutil.ToFloat64(c.b.retries); n != 1 {
		t.Errorf("retries = %v, want 1", n)
	}
	if e, status, _ := c.do("POST", "/x", "data"); status != 200 || e != next {
		t.Errorf("POST after failure: status %d from %s", status, e)
	}
}

func TestHealthCheckFollowsEdgeState(t *testing.T) {
	c := newCluster(t, 1, ok)
	var addr string
	for addr = range c.servers {
	}
	c.b.healthy[addr].Store(false)
	go c.b.CheckHealth(t.Context(), 10*time.Millisecond)
	waitFor := func(want bool) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); c.b.healthy[addr].Load() != want; {
			if time.Now().After(deadline) {
				t.Fatalf("healthy never became %v", want)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	waitFor(true)
	c.servers[addr].Close()
	waitFor(false)
}

func TestWritesAreNotRepeatedAfterReachingAnEdge(t *testing.T) {
	calls := make(chan struct{}, 10)
	c := newCluster(t, 3, func(w http.ResponseWriter, r *http.Request) {
		calls <- struct{}{}
		panic(http.ErrAbortHandler)
	})
	if _, status, _ := c.do("DELETE", "/x", ""); status != 502 {
		t.Errorf("status = %d, want 502", status)
	}
	if len(calls) != 1 {
		t.Errorf("DELETE was sent %d times", len(calls))
	}
}

func TestAllEdgesDown(t *testing.T) {
	c := newCluster(t, 2, ok)
	for _, s := range c.servers {
		s.Close()
	}
	if _, status, _ := c.do("GET", "/x", ""); status != 502 {
		t.Errorf("status = %d, want 502", status)
	}
}

func TestForwardedForCannotBeForged(t *testing.T) {
	c := newCluster(t, 1, ok)
	if _, _, got := c.do("GET", "/x", ""); got != "127.0.0.1" {
		t.Errorf("edge saw X-Forwarded-For %q", got)
	}
}
