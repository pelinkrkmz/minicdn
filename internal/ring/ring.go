// Package ring implements consistent hashing: it assigns keys to nodes so that
// adding or removing a node moves only the keys that have to move.
package ring

import (
	"slices"
	"strconv"

	"github.com/cespare/xxhash/v2"
)

// pointsPerNode is the number of positions each node takes on the ring. More
// points spread the keys more evenly.
const pointsPerNode = 200

type point struct {
	hash uint64
	node string
}

// Ring is immutable and therefore safe for concurrent use.
type Ring struct {
	points []point
	nodes  int
}

// New builds a ring. Node names must be unique; the order does not matter.
func New(nodes ...string) *Ring {
	r := &Ring{nodes: len(nodes)}
	for _, n := range nodes {
		for i := range pointsPerNode {
			r.points = append(r.points, point{xxhash.Sum64String(n + "#" + strconv.Itoa(i)), n})
		}
	}
	slices.SortFunc(r.points, func(a, b point) int {
		if a.hash != b.hash {
			if a.hash < b.hash {
				return -1
			}
			return 1
		}
		if a.node < b.node {
			return -1
		}
		return 1
	})
	return r
}

// Lookup returns every node in order of preference for key: the owner first,
// then the nodes that take over if the ones before them are down.
func (r *Ring) Lookup(key string) []string {
	h := xxhash.Sum64String(key)
	start, _ := slices.BinarySearchFunc(r.points, h, func(p point, h uint64) int {
		switch {
		case p.hash < h:
			return -1
		case p.hash > h:
			return 1
		}
		return 0
	})
	order := make([]string, 0, r.nodes)
	for i := range r.points {
		n := r.points[(start+i)%len(r.points)].node
		if !slices.Contains(order, n) {
			if order = append(order, n); len(order) == r.nodes {
				break
			}
		}
	}
	return order
}
