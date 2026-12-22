// Package cache implements an in-memory HTTP object cache bounded by bytes,
// with TTL expiry and least-recently-used eviction.
package cache

import (
	"container/list"
	"net/http"
	"sync"
	"time"
)

// entryOverhead approximates the bookkeeping cost of one entry, so that many
// tiny objects cannot grow memory far beyond the configured limit.
const entryOverhead = 256

// Entry is a cached response. It is shared between requests: treat Header and
// Body as read-only once stored.
type Entry struct {
	Header     http.Header
	Body       []byte
	StoredAt   time.Time
	InitialAge time.Duration // age the response already had when it reached us
	ExpiresAt  time.Time
	StaleUntil time.Time // until then, usable if the origin fails; zero means never
}

// Result describes the outcome of a lookup.
type Result int

const (
	Miss Result = iota
	Expired
	Stale     // expired, but usable if the origin fails
	StaleHeld // like Stale, and the origin failed too recently to ask again
	Hit
)

type item struct {
	key   string
	entry *Entry
	size  int64

	retryAt time.Time // see HoldOff
}

// Cache is safe for concurrent use.
type Cache struct {
	mu       sync.Mutex
	maxBytes int64
	used     int64
	evicted  uint64
	order    *list.List // front = most recently used
	items    map[string]*list.Element
	now      func() time.Time
}

// New returns a cache holding at most maxBytes. now is the clock; nil means
// time.Now (tests inject a fake one instead of sleeping).
func New(maxBytes int64, now func() time.Time) *Cache {
	if now == nil {
		now = time.Now
	}
	return &Cache{
		maxBytes: maxBytes,
		order:    list.New(),
		items:    make(map[string]*list.Element),
		now:      now,
	}
}

// Get looks up key. The entry is non-nil for Hit, Stale and StaleHeld. An entry
// that is no longer usable at all is removed and reported as Expired.
func (c *Cache) Get(key string) (*Entry, Result) {
	c.mu.Lock()
	defer c.mu.Unlock()

	el, ok := c.items[key]
	if !ok {
		return nil, Miss
	}
	it := el.Value.(*item)
	now := c.now()
	fresh := now.Before(it.entry.ExpiresAt)
	if !fresh && !now.Before(it.entry.StaleUntil) {
		c.remove(el)
		return nil, Expired
	}
	c.order.MoveToFront(el)
	switch {
	case fresh:
		return it.entry, Hit
	case now.Before(it.retryAt):
		return it.entry, StaleHeld
	default:
		return it.entry, Stale
	}
}

// HoldOff makes Get report StaleHeld until t. It does nothing if e has been
// replaced or removed in the meantime.
func (c *Cache) HoldOff(key string, e *Entry, t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		if it := el.Value.(*item); it.entry == e {
			it.retryAt = t
		}
	}
}

// Set stores e, evicting the least recently used entries to make room. It
// returns false if e alone is larger than the whole cache.
func (c *Cache) Set(key string, e *Entry) bool {
	size := sizeOf(key, e)

	c.mu.Lock()
	defer c.mu.Unlock()

	if el, ok := c.items[key]; ok {
		c.remove(el)
	}
	if size > c.maxBytes {
		return false
	}
	for c.used+size > c.maxBytes {
		c.remove(c.order.Back())
		c.evicted++
	}
	c.items[key] = c.order.PushFront(&item{key: key, entry: e, size: size})
	c.used += size
	return true
}

// Delete removes key and reports whether it was present.
func (c *Cache) Delete(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if ok {
		c.remove(el)
	}
	return ok
}

// DeleteFunc removes all entries whose key satisfies match and returns how many
// there were. It visits every key.
func (c *Cache) DeleteFunc(match func(key string) bool) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for key, el := range c.items {
		if match(key) {
			c.remove(el)
			n++
		}
	}
	return n
}

// Usage returns the number of entries and the bytes they account for.
func (c *Cache) Usage() (entries int, bytes int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.items), c.used
}

// Evictions returns how many entries were removed to make room for others.
func (c *Cache) Evictions() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.evicted
}

// remove must be called with mu held.
func (c *Cache) remove(el *list.Element) {
	it := c.order.Remove(el).(*item)
	delete(c.items, it.key)
	c.used -= it.size
}

func sizeOf(key string, e *Entry) int64 {
	n := entryOverhead + len(key) + len(e.Body)
	for k, vs := range e.Header {
		n += len(k)
		for _, v := range vs {
			n += len(v)
		}
	}
	return int64(n)
}
