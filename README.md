# MiniCDN

A small content delivery network written in Go, built to learn how CDNs work
from the inside: caching, origin protection, distribution and observability.

**Status:** stage 2 of 5. A single caching edge node that shields its origin works today.

```
client ──> edge (cache) ──MISS──> origin
             │
             └──HIT──> answered from memory
```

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
`go run ./cmd/burst -n 1000` while the demo below is running.

## Try it

Requires Go 1.27+. Run each command in its own terminal:

```
go run ./cmd/origin
go run ./cmd/edge
curl -i http://127.0.0.1:8080/
```

The demo origin takes 200 ms per request. Repeat the `curl` and watch `X-Cache`
change from `MISS` to `HIT`; after 10 seconds it becomes `EXPIRED`.
Then stop the origin: the page stays up and turns `STALE`.
`/account` is marked `private, no-store` and is never cached.

| `X-Cache` | Meaning |
|---|---|
| `HIT` | served from the edge |
| `MISS` | not cached, fetched from the origin |
| `EXPIRED` | the cached copy was too old, fetched again |
| `COALESCED` | waited for an identical request already on its way to the origin |
| `STALE` | expired copy, served because the origin is failing |
| `BYPASS` | not eligible for the cache (e.g. `POST`, `Authorization`) |

## What the edge does

- Standard library only, no third-party dependencies.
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

## Roadmap

- [x] 1. Edge cache
- [x] 2. Origin shielding: request coalescing, stale-if-error
- [ ] 3. Multiple edges: consistent hashing, purge over Redis
- [ ] 4. Prometheus metrics and a Grafana dashboard
- [ ] 5. CI, load tests and a comparison with NGINX

## Tests

```
go test ./...
```
