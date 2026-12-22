# MiniCDN

[![CI](https://github.com/pelinkrkmz/minicdn/actions/workflows/ci.yml/badge.svg)](https://github.com/pelinkrkmz/minicdn/actions/workflows/ci.yml)

A small content delivery network written in Go, built to learn how CDNs work
from the inside: caching, origin protection, distribution and observability.

**Status:** stage 4 of 5. A monitored cluster of caching edges behind a load balancer works today.

```
                          ┌──> edge1 ──┐
client ──> load balancer ─┼──> edge2 ──┼──> origin
         (consistent hash)└──> edge3 ──┘
                                 ▲
             purge ──> Redis ────┘  (stream, read by every edge)
```

## Try it

Requires Go 1.27+, nothing else:

```
go run ./cmd/demo
```

This starts the whole cluster and lets you break it: type `stop edge1` or
`stop origin` and see what happens. In a second terminal:

```
curl -i http://127.0.0.1:8000/news     # look at X-Cache and X-Edge
go run ./cmd/purge /news               # remove it from every edge
go run ./cmd/burst -n 1000 -url http://127.0.0.1:8000/hot
```

(On Windows use `curl.exe` in PowerShell. Git Bash rewrites `/news` into a
Windows path.) The demo origin takes 200 ms per request and allows caching for
10 seconds; `/account` is `private, no-store` and never cached.

| `X-Cache` | Meaning |
|---|---|
| `HIT` | served from the edge |
| `MISS` | not cached, fetched from the origin |
| `EXPIRED` | the cached copy was too old, fetched again |
| `COALESCED` | waited for an identical request already on its way to the origin |
| `STALE` | expired copy, served because the origin is failing |
| `BYPASS` | not eligible for the cache (e.g. `POST`, `Authorization`) |

## Origin shielding, measured

1000 simultaneous requests for a page that is not cached yet:

| | Origin requests | Successful responses |
|---|---|---|
| Plain cache (stage 1) | 246-408 | 359-430 of 1000 |
| With request coalescing | **1** | **1000 of 1000** |

With the origin **switched off** and the cached copy expired, 1000 of 1000
requests were still answered, from the stale copy.

Three runs each, everything on one Windows laptop, demo origin with 200 ms
latency. The stage 1 failures are connections the overloaded origin's machine
refused; the exact number depends on the operating system. This shows the
effect, it is not a throughput benchmark. Reproduce it with
`go run ./cmd/burst -n 1000 -url http://127.0.0.1:8000/hot` while the demo is running.

## The cluster

- **Consistent hashing** sends each path to one edge, so objects are not cached
  three times. Growing from 3 to 4 edges moves 22% of the keys; `hash % n`
  would move 75% and empty most of the cache (`go test -v ./internal/ring`).
- **Failover:** when an edge dies, its paths move to the next edge on the ring.
  The request that discovers the failure is retried, so the visitor does not
  notice. Writes are never sent twice once an edge may have seen them.
- **Purge** goes through a Redis *stream*, not Pub/Sub. Pub/Sub forgets messages
  for disconnected subscribers, and such an edge would keep serving purged
  content. An edge here catches up from the last entry it read; if that history
  is gone, it drops its whole cache.
- **Redis is not in the request path.** If it is down, the CDN keeps serving
  and only purges are delayed.

## Monitoring

![Grafana dashboard during an edge crash and an origin outage](docs/dashboard.jpg)

50 requests per second while things break. `edge2` crashes at 18:17:06 and its
paths move to the other edges. At about 18:17:30 the origin goes down: `HIT` turns
into `STALE`, and visitors keep getting their pages until it returns. Only pages
that had never been cached fail.

The edges and the load balancer expose Prometheus metrics on separate, private
ports (9100-9103). To see them in Grafana, unpack
[Prometheus](https://prometheus.io/download/) into `.tools/prometheus` and
[Grafana OSS](https://grafana.com/grafana/download?edition=oss) into
`.tools/grafana` (no installation or Docker needed), then:

```
go run ./cmd/demo -monitor
```

Open http://127.0.0.1:3000, type `start traffic` in the demo and break things.
The dashboard is provisioned from [`deploy/grafana`](deploy/grafana).

- **Paths are not a metric label.** Each distinct value creates a time series,
  so anyone requesting random URLs could exhaust Prometheus.
- **Common series start at zero.** `rate()` cannot see the first increase of a
  series that appears with a value, and the first burst would be missing.

## What the edge does

- LRU cache limited by **bytes**, not by number of objects.
- Freshness from `s-maxage`, `max-age`, `Expires` and `Age` (RFC 9111).
- Never stores `private`, `no-store`, `no-cache` or `Set-Cookie` responses.
- Request coalescing: one origin fetch per object, however many clients wait.
  It continues even if the client that started it disconnects.
- Stale-if-error (RFC 5861) on connection errors, truncated bodies and
  500/502/503/504, unless the origin forbids it (e.g. `must-revalidate`).
- After a failure the origin is left alone for 5 seconds per object.
- Answers `HEAD`, `Range` and conditional requests from cached objects.
- Successful writes (`POST`, `PUT`, `DELETE`...) invalidate the cached URL,
  including a fetch that is still in progress.

## Design decisions and limits

- **Client `no-cache` is ignored**, so visitors cannot force load on the origin.
- **`X-Forwarded-Host` is not forwarded.** It is not in the cache key, so
  honouring it could allow cache poisoning.
- **Only `200` responses are cached**, and any `Vary` other than
  `Accept-Encoding` disables caching. Per-variant keys are not implemented.
- **Bodies are stored uncompressed**; the edge does not compress yet.
- **Cacheable objects are read completely before the first byte is sent.** This
  costs some time to first byte, but a slow client cannot hold up the others
  and a broken transfer can still be replaced by a stale copy. Objects over the
  size limit are streamed.
- **Concurrent requests for an uncacheable page wait for the first response
  headers** before going to the origin themselves. Remembering uncacheable URLs
  ("hit-for-miss") would avoid this.

- **One very popular path is served by one edge.** Real CDNs replicate hot
  objects; bounded-load hashing would be the next step.
- **A `POST` invalidates only the edge that handled it.** Copies left on other
  edges by a failover live until their TTL ends or they are purged.
- **The load balancer is a single point of failure** here. Real CDNs use DNS or
  anycast in front of several.
- **The demo uses miniredis**, an in-memory substitute for Redis. The outage
  tests do too; the delivery test also runs against a real Redis in CI.

## Roadmap

- [x] 1. Edge cache
- [x] 2. Origin shielding: request coalescing, stale-if-error
- [x] 3. Multiple edges: consistent hashing, failover, purge over Redis
- [x] 4. Prometheus metrics and a Grafana dashboard
- [ ] 5. CI, load tests and a comparison with NGINX

## Tests and benchmark

```
go test ./...          # add -race if a C compiler is installed
```

CI runs them with the race detector. The
[Benchmark workflow](.github/workflows/bench.yml) compares one edge with NGINX
doing the same job ([configuration](bench/nginx.conf), [script](bench/run.sh))
on a Linux runner and writes the results to the run's summary.
