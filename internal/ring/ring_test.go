package ring

import (
	"fmt"
	"slices"
	"testing"

	"github.com/cespare/xxhash/v2"
)

const keys = 100_000

func key(i int) string { return fmt.Sprintf("/images/%d.jpg", i) }

func TestKeysAreSpreadEvenly(t *testing.T) {
	r := New("a", "b", "c")
	count := map[string]int{}
	for i := range keys {
		count[r.Lookup(key(i))[0]]++
	}
	for n, c := range count {
		if share := float64(c) / keys; share < 0.25 || share > 0.42 {
			t.Errorf("node %s owns %.1f%% of the keys", n, share*100)
		}
	}
	t.Logf("distribution: %v", count)
}

func TestAddingNodeMovesOnlyItsShare(t *testing.T) {
	before, after := New("a", "b", "c"), New("d", "c", "b", "a")
	moved, movedModulo := 0, 0
	for i := range keys {
		old, now := before.Lookup(key(i))[0], after.Lookup(key(i))[0]
		if old != now {
			moved++
			if now != "d" {
				t.Fatalf("%s moved from %s to %s, not to the new node", key(i), old, now)
			}
		}
		if h := xxhash.Sum64String(key(i)); h%3 != h%4 {
			movedModulo++
		}
	}
	if share := float64(moved) / keys; share < 0.18 || share > 0.33 {
		t.Errorf("%.1f%% of the keys moved, want about 25%%", share*100)
	}
	t.Logf("3 -> 4 nodes: ring moved %.1f%%, hash %% n would move %.1f%%",
		float64(moved)*100/keys, float64(movedModulo)*100/keys)
}

func TestFallbackIsTheOwnerOnceNodeIsGone(t *testing.T) {
	all, without := New("a", "b", "c"), New("a", "c")
	for i := range 1000 {
		order := all.Lookup(key(i))
		if len(order) != 3 {
			t.Fatalf("order = %v", order)
		}
		order = slices.DeleteFunc(order, func(n string) bool { return n == "b" })
		if want := without.Lookup(key(i)); !slices.Equal(order, want) {
			t.Fatalf("got %v, want %v", order, want)
		}
	}
}

func TestEmptyRing(t *testing.T) {
	if got := New().Lookup("x"); len(got) != 0 {
		t.Errorf("got %v", got)
	}
}
