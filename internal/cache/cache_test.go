package cache

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func entry(clk *clock, size int, ttl time.Duration) *Entry {
	return &Entry{Body: make([]byte, size), StoredAt: clk.t, ExpiresAt: clk.t.Add(ttl)}
}

func TestExpiry(t *testing.T) {
	clk := &clock{time.Unix(1000, 0)}
	c := New(10_000, clk.now)
	c.Set("a", entry(clk, 10, 5*time.Second))

	clk.t = clk.t.Add(5*time.Second - 1)
	if _, res := c.Get("a"); res != Hit {
		t.Fatalf("just before expiry: got %v, want Hit", res)
	}
	clk.t = clk.t.Add(1)
	if _, res := c.Get("a"); res != Expired {
		t.Fatalf("at expiry: got %v, want Expired", res)
	}
	if n, b := c.Usage(); n != 0 || b != 0 {
		t.Fatalf("expired entry still accounted: %d entries, %d bytes", n, b)
	}
}

func TestStaleAndHoldOff(t *testing.T) {
	clk := &clock{time.Unix(1000, 0)}
	c := New(10_000, clk.now)
	e := entry(clk, 10, 5*time.Second)
	e.StaleUntil = clk.t.Add(60 * time.Second)
	c.Set("a", e)

	expect := func(at int64, want Result) {
		t.Helper()
		clk.t = time.Unix(1000+at, 0)
		if _, got := c.Get("a"); got != want {
			t.Errorf("after %ds: got %v, want %v", at, got, want)
		}
	}
	expect(4, Hit)
	expect(5, Stale)
	c.HoldOff("a", &Entry{}, clk.t.Add(time.Hour)) // a different entry: ignored
	expect(6, Stale)
	c.HoldOff("a", e, clk.t.Add(5*time.Second))
	expect(10, StaleHeld)
	expect(11, Stale)
	expect(60, Expired)
	expect(60, Miss)
}

func TestEvictsLeastRecentlyUsed(t *testing.T) {
	clk := &clock{time.Unix(1000, 0)}
	one := sizeOf("a", entry(clk, 100, time.Minute))
	c := New(2*one, clk.now)

	c.Set("a", entry(clk, 100, time.Minute))
	c.Set("b", entry(clk, 100, time.Minute))
	c.Get("a") // b is now the least recently used
	c.Set("c", entry(clk, 100, time.Minute))

	for key, want := range map[string]Result{"a": Hit, "b": Miss, "c": Hit} {
		if _, got := c.Get(key); got != want {
			t.Errorf("%s: got %v, want %v", key, got, want)
		}
	}
	if n := c.Evictions(); n != 1 {
		t.Errorf("evictions = %d, want 1", n)
	}
}

func TestReplaceAndDeleteKeepAccounting(t *testing.T) {
	clk := &clock{time.Unix(1000, 0)}
	c := New(10_000, clk.now)
	c.Set("a", entry(clk, 1000, time.Minute))
	c.Set("a", entry(clk, 10, time.Minute))
	if n, b := c.Usage(); n != 1 || b != sizeOf("a", entry(clk, 10, 0)) {
		t.Fatalf("after replace: %d entries, %d bytes", n, b)
	}
	if !c.Delete("a") || c.Delete("a") {
		t.Fatal("Delete should report presence exactly once")
	}
	if n, b := c.Usage(); n != 0 || b != 0 {
		t.Fatalf("after delete: %d entries, %d bytes", n, b)
	}
}

func TestTooLargeEntryDoesNotEvictOthers(t *testing.T) {
	clk := &clock{time.Unix(1000, 0)}
	c := New(1000, clk.now)
	c.Set("small", entry(clk, 10, time.Minute))
	if c.Set("huge", entry(clk, 5000, time.Minute)) {
		t.Fatal("huge entry was accepted")
	}
	if _, res := c.Get("small"); res != Hit {
		t.Fatal("small entry was evicted by a rejected one")
	}
}

func TestConcurrentUseStaysWithinLimit(t *testing.T) {
	c := New(20_000, nil)
	var wg sync.WaitGroup
	for g := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 2000 {
				key := fmt.Sprint((i * (g + 1)) % 100)
				c.Set(key, &Entry{Body: make([]byte, i%500), ExpiresAt: time.Now().Add(time.Minute)})
				c.Get(key)
				if i%7 == 0 {
					c.Delete(key)
				}
			}
		}()
	}
	wg.Wait()
	if _, b := c.Usage(); b < 0 || b > 20_000 {
		t.Fatalf("usage out of bounds: %d", b)
	}
}
