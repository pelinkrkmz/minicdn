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
}

// Result describes the outcome of a lookup.
type Result int

const (
	Miss Result = iota
	Expired
	Hit
)

type item struct {
	key   string
	entry *Entry
	size  int64
}

// Cache is safe for concurrent use.
type Cache struct {
	mu       sync.Mutex
	maxBytes int64
	used     int64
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

// Get returns the entry for key if it is still fresh. An expired entry is
// removed and reported as Expired.
func (c *Cache) Get(key string) (*Entry, Result) {
	c.mu.Lock()
	defer c.mu.Unlock()

	el, ok := c.items[key]
	if !ok {
		return nil, Miss
	}
	it := el.Value.(*item)
	if !c.now().Before(it.entry.ExpiresAt) {
		c.remove(el)
		return nil, Expired
	}
	c.order.MoveToFront(el)
	return it.entry, Hit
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

// Usage returns the number of entries and the bytes they account for.
func (c *Cache) Usage() (entries int, bytes int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.items), c.used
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
