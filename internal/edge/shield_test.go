package edge

import (
	"context"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// gated returns an origin that reports each arrival and then waits for release.
func gated(next http.HandlerFunc) (h http.HandlerFunc, arrived chan struct{}, release chan struct{}) {
	arrived, release = make(chan struct{}, 1000), make(chan struct{})
	return func(w http.ResponseWriter, r *http.Request) {
		arrived <- struct{}{}
		<-release
		next(w, r)
	}, arrived, release
}

// burst sends n concurrent GETs and returns how often each X-Cache value and
// status code occurred.
func (e *env) burst(n int) (wait func() (xcache map[string]int, codes map[int]int)) {
	var mu sync.Mutex
	var wg sync.WaitGroup
	xcache, codes := map[string]int{}, map[int]int{}
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.Get(e.url + "/a")
			if err != nil {
				e.t.Error(err)
				return
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			mu.Lock()
			defer mu.Unlock()
			xcache[resp.Header.Get("X-Cache")]++
			codes[resp.StatusCode]++
		}()
	}
	return func() (map[string]int, map[int]int) { wg.Wait(); return xcache, codes }
}

func TestConcurrentMissesShareOneFetch(t *testing.T) {
	h, arrived, release := gated(respond("x", "Cache-Control", "max-age=60"))
	e := setup(t, h)
	wait := e.burst(50)
	<-arrived
	time.Sleep(50 * time.Millisecond) // let the others queue up
	close(release)

	xcache, codes := wait()
	if e.hits.Load() != 1 || codes[200] != 50 {
		t.Errorf("origin hits = %d, codes = %v", e.hits.Load(), codes)
	}
	if xcache["MISS"] != 1 || xcache["COALESCED"] == 0 {
		t.Errorf("X-Cache = %v", xcache)
	}
}

func TestUncacheableResponsesAreNotShared(t *testing.T) {
	h, arrived, release := gated(respond("x", "Cache-Control", "private"))
	e := setup(t, h)
	wait := e.burst(10)
	<-arrived
	time.Sleep(50 * time.Millisecond)
	close(release)
	if _, codes := wait(); codes[200] != 10 || e.hits.Load() != 10 {
		t.Errorf("codes = %v, origin hits = %d, want 10 each", codes, e.hits.Load())
	}
}

func TestFetchSurvivesLeaderDisconnect(t *testing.T) {
	h, arrived, release := gated(respond("x", "Cache-Control", "max-age=60"))
	e := setup(t, h)

	ctx, cancel := context.WithCancel(context.Background())
	leaderGone := make(chan struct{})
	go func() {
		defer close(leaderGone)
		req, _ := http.NewRequestWithContext(ctx, "GET", e.url+"/a", nil)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	<-arrived
	wait := e.burst(5)
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-leaderGone
	time.Sleep(50 * time.Millisecond) // let the edge notice the disconnect
	close(release)

	if _, codes := wait(); codes[200] != 5 || e.hits.Load() != 1 {
		t.Errorf("codes = %v, origin hits = %d", codes, e.hits.Load())
	}
}

func TestUncacheableStreamStopsWithItsClient(t *testing.T) {
	stopped := make(chan struct{})
	e := setup(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(stopped)
	})
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", e.url+"/a", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	resp.Body.Close()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("origin stream kept running after the client left")
	}
}

func TestWriteDuringFetchKeepsOldResponseOut(t *testing.T) {
	arrived, release := make(chan struct{}), make(chan struct{})
	var gets atomic.Int64
	e := setup(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=60")
		if r.Method == "GET" && gets.Add(1) == 1 {
			close(arrived)
			<-release
			io.WriteString(w, "old")
			return
		}
		io.WriteString(w, "new")
	})
	wait := e.burst(1)
	<-arrived
	e.do("POST", "/a")
	close(release)
	wait()
	if _, body := e.do("GET", "/a"); body != "new" {
		t.Errorf("body = %q, want the version after the write", body)
	}
}

func TestStaleServedWhenOriginFails(t *testing.T) {
	failures := map[string]http.HandlerFunc{
		"503": func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) },
		"connection dropped": func(w http.ResponseWriter, r *http.Request) {
			panic(http.ErrAbortHandler)
		},
		"truncated body": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "max-age=10")
			w.Header().Set("Content-Length", "100")
			io.WriteString(w, "part")
		},
	}
	for name, fail := range failures {
		t.Run(name, func(t *testing.T) {
			var down atomic.Bool
			ok := respond("good", "Cache-Control", "max-age=10, stale-if-error=60")
			e := setup(t, func(w http.ResponseWriter, r *http.Request) {
				if down.Load() {
					fail(w, r)
					return
				}
				ok(w, r)
			})
			e.do("GET", "/a")
			down.Store(true)
			e.now = e.now.Add(11 * time.Second)

			resp, body := e.do("GET", "/a")
			// Not a fixed number: net/http itself retries a GET once when a
			// reused connection is dropped.
			asked := e.hits.Load()
			e.want(resp, "STALE", asked)
			if resp.StatusCode != 200 || body != "good" {
				t.Errorf("got %d %q", resp.StatusCode, body)
			}
			// The failing origin is left alone for a moment...
			resp, _ = e.do("GET", "/a")
			e.want(resp, "STALE", asked)

			// ...and used again once it has recovered.
			down.Store(false)
			e.now = e.now.Add(retryDelay)
			resp, _ = e.do("GET", "/a")
			e.want(resp, "EXPIRED", asked+1)
			resp, _ = e.do("GET", "/a")
			e.want(resp, "HIT", asked+1)
		})
	}
}

func TestStaleNotServedWhenForbiddenOrTooOld(t *testing.T) {
	cases := map[string]string{
		"must-revalidate": "max-age=10, stale-if-error=60, must-revalidate",
		"s-maxage":        "s-maxage=10, stale-if-error=60",
		"grace is over":   "max-age=10, stale-if-error=5",
	}
	for name, cc := range cases {
		t.Run(name, func(t *testing.T) {
			var down atomic.Bool
			e := setup(t, func(w http.ResponseWriter, r *http.Request) {
				if down.Load() {
					w.WriteHeader(503)
					return
				}
				respond("good", "Cache-Control", cc)(w, r)
			})
			e.do("GET", "/a")
			down.Store(true)
			e.now = e.now.Add(16 * time.Second)
			if resp, _ := e.do("GET", "/a"); resp.StatusCode != 503 {
				t.Errorf("status = %d, want the origin's 503", resp.StatusCode)
			}
		})
	}
}

func TestPurge(t *testing.T) {
	e := setup(t, respond("x", "Cache-Control", "max-age=60"))
	for _, p := range []string{"/caf%C3%A9?v=1", "/caf%C3%A9?v=2", "/other"} {
		e.do("GET", p)
	}
	if n := e.handler.Purge(func(path string) bool { return path == "/café" }); n != 2 {
		t.Errorf("purged %d objects, want 2", n)
	}
	resp, _ := e.do("GET", "/other")
	e.want(resp, "HIT", 3)
	resp, _ = e.do("GET", "/caf%C3%A9?v=1")
	e.want(resp, "MISS", 4)
}

func TestPurgeDuringFetchKeepsOldResponseOut(t *testing.T) {
	h, arrived, release := gated(respond("x", "Cache-Control", "max-age=60"))
	e := setup(t, h)
	wait := e.burst(1)
	<-arrived
	e.handler.Purge(func(string) bool { return true })
	close(release)
	wait()
	resp, _ := e.do("GET", "/a")
	e.want(resp, "MISS", 2)
}
