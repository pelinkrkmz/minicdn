// Package purge distributes cache invalidations to all edges through a Redis
// stream.
//
// A stream is used instead of Pub/Sub because Pub/Sub forgets messages for
// subscribers that are disconnected: such an edge would keep serving purged
// content. With a stream it catches up from the last entry it has read.
package purge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	streamKey = "minicdn:purges"
	maxLen    = 10_000 // edges that fall further behind drop their whole cache
	blockTime = 2 * time.Second
)

type Kind string

const (
	URL    Kind = "url"    // one path, with every query string
	Prefix Kind = "prefix" // all paths starting with Path
	All    Kind = "all"

	marker Kind = "marker" // written by edges to mark their starting point
)

type Purge struct {
	Kind Kind
	Path string // decoded; empty for All
}

// Parse builds a purge from user input such as "/news" or, for a prefix,
// "/images/*". "*" and "/*" mean everything.
func Parse(s string) (Purge, error) {
	if s == "*" || s == "/*" {
		return Purge{Kind: All}, nil
	}
	if !strings.HasPrefix(s, "/") {
		return Purge{}, fmt.Errorf("%q: path must start with /", s)
	}
	if strings.ContainsAny(s, "?#") {
		return Purge{}, fmt.Errorf("%q: give the path only, all query strings are purged", s)
	}
	kind := URL
	if rest, ok := strings.CutSuffix(s, "*"); ok {
		kind, s = Prefix, rest
	}
	path, err := url.PathUnescape(s)
	if err != nil {
		return Purge{}, err
	}
	return Purge{Kind: kind, Path: path}, nil
}

// Matches reports whether the purge covers a decoded path. An unknown kind
// matches everything: purging too much is safe, purging too little is not.
func (p Purge) Matches(path string) bool {
	switch p.Kind {
	case URL:
		return path == p.Path
	case Prefix:
		return strings.HasPrefix(path, p.Path)
	default:
		return true
	}
}

// Publish sends p to all edges.
func Publish(ctx context.Context, rdb *redis.Client, p Purge) error {
	_, err := add(ctx, rdb, p)
	return err
}

func add(ctx context.Context, rdb *redis.Client, p Purge) (id string, err error) {
	return rdb.XAdd(ctx, &redis.XAddArgs{
		Stream: streamKey, MaxLen: maxLen, Approx: true,
		Values: []string{"kind", string(p.Kind), "path", p.Path},
	}).Result()
}

// Subscribe calls apply for every purge until ctx is done. While Redis is
// unreachable the edge keeps serving, and it catches up afterwards. If purges
// may have been lost, apply gets a purge of everything.
func Subscribe(ctx context.Context, rdb *redis.Client, logger *slog.Logger, apply func(Purge)) {
	last := "" // ID of the last entry read
	connected := true
	for ctx.Err() == nil {
		next, err := poll(ctx, rdb, last, logger, apply)
		last = next
		if ok := err == nil; ok != connected && ctx.Err() == nil {
			connected = ok
			logger.Warn("purge stream connection changed", "connected", ok, "err", err)
		}
		if err != nil {
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		}
	}
}

// poll reads one batch and returns the new last ID.
func poll(ctx context.Context, rdb *redis.Client, last string, logger *slog.Logger, apply func(Purge)) (string, error) {
	// As long as our last entry still exists, nothing after it can have been
	// trimmed. If it is gone (we fell too far behind, or Redis lost its data)
	// start again from a new marker with an empty cache.
	known := false
	if last != "" {
		entries, err := rdb.XRange(ctx, streamKey, last, last).Result()
		if err != nil {
			return last, err
		}
		known = len(entries) == 1
	}
	if !known {
		id, err := add(ctx, rdb, Purge{Kind: marker})
		if err != nil {
			return last, err
		}
		if last != "" {
			logger.Warn("purge history lost, dropping the whole cache")
		}
		apply(Purge{Kind: All}) // after the marker, so nothing slips in between
		last = id
	}

	streams, err := rdb.XRead(ctx, &redis.XReadArgs{
		Streams: []string{streamKey, last}, Count: 100, Block: blockTime,
	}).Result()
	if errors.Is(err, redis.Nil) {
		return last, nil // nothing new
	}
	if err != nil {
		return last, err
	}
	for _, s := range streams {
		for _, m := range s.Messages {
			kind, _ := m.Values["kind"].(string)
			path, _ := m.Values["path"].(string)
			if p := (Purge{Kind: Kind(kind), Path: path}); p.Kind != marker {
				apply(p)
				logger.Info("purged", "kind", kind, "path", path)
			}
			last = m.ID
		}
	}
	return last, nil
}
