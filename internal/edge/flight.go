package edge

import (
	"sync"

	"github.com/pelinkrkmz/minicdn/internal/cache"
)

type outcome int

const (
	pending     outcome = iota
	stored              // entry holds the response
	uncacheable         // every request must ask the origin itself
	failed              // the origin could not be reached or broke off
)

// flight is one origin fetch that several requests may be waiting for. outcome
// and entry may be read only after done is closed.
type flight struct {
	done    chan struct{}
	outcome outcome
	entry   *cache.Entry
}

// flights makes sure there is at most one cacheable fetch per key at a time.
type flights struct {
	cache *cache.Cache
	mu    sync.Mutex
	byKey map[string]*flight
}

// join returns the flight for key. The caller that starts it is the leader and
// must call finish.
func (g *flights) join(key string) (f *flight, leader bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if f, ok := g.byKey[key]; ok {
		return f, false
	}
	f = &flight{done: make(chan struct{})}
	g.byKey[key] = f
	return f, true
}

// finish publishes the result, stores a cacheable one and wakes the waiters.
// Only the first call for a flight has an effect.
func (g *flights) finish(key string, f *flight, o outcome, e *cache.Entry) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if f.outcome != pending {
		return
	}
	// If the key was invalidated meanwhile, this response may predate the
	// write, so it must not enter the cache.
	if g.byKey[key] == f {
		delete(g.byKey, key)
		if o == stored {
			g.cache.Set(key, e)
		}
	}
	f.outcome, f.entry = o, e
	close(f.done)
}

// invalidate drops the cached copy and detaches any fetch in progress, so
// later requests cannot receive its possibly outdated response.
func (g *flights) invalidate(key string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.byKey, key)
	g.cache.Delete(key)
}

// purge is invalidate for all keys that satisfy match.
func (g *flights) purge(match func(key string) bool) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	for key := range g.byKey {
		if match(key) {
			delete(g.byKey, key)
		}
	}
	return g.cache.DeleteFunc(match)
}
