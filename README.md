# MiniCDN

A small content delivery network written in Go, built to learn how CDNs work
from the inside: caching, origin protection, distribution and observability.

**Status:** stage 1 of 5. A single caching edge node works today.

```
client ──> edge (cache) ──MISS──> origin
             │
             └──HIT──> answered from memory
```

## Try it

Requires Go 1.27+. Run each command in its own terminal:

```
go run ./cmd/origin
go run ./cmd/edge
curl -i http://127.0.0.1:8080/
```

The demo origin takes 200 ms per request. Repeat the `curl` and watch `X-Cache`
change from `MISS` to `HIT`; after 10 seconds it becomes `EXPIRED`.
`/account` is marked `private, no-store` and is never cached.

| `X-Cache` | Meaning |
|---|---|
| `HIT` | served from the edge |
| `MISS` | not cached, fetched from the origin |
| `EXPIRED` | the cached copy was too old, fetched again |
| `BYPASS` | not eligible for the cache (e.g. `POST`, `Authorization`) |

## What the edge does

- Standard library only, no third-party dependencies.
- LRU cache limited by **bytes**, not by number of objects.
- Freshness from `s-maxage`, `max-age`, `Expires` and `Age` (RFC 9111).
- Never stores `private`, `no-store`, `no-cache` or `Set-Cookie` responses.
- Streams to the client while filling the cache; truncated or oversized bodies
  are not stored.
- Answers `HEAD`, `Range` and conditional requests from cached objects.
- Successful writes (`POST`, `PUT`, `DELETE`...) invalidate the cached URL.

## Design decisions and limits

- **Client `no-cache` is ignored**, so visitors cannot force load on the origin.
- **`X-Forwarded-Host` is not forwarded.** It is not in the cache key, so
  honouring it could allow cache poisoning.
- **Only `200` responses are cached**, and any `Vary` other than
  `Accept-Encoding` disables caching. Per-variant keys are not implemented.
- **Bodies are stored uncompressed**; the edge does not compress yet.
- **Concurrent misses each reach the origin.** Stage 2 fixes this.

## Roadmap

- [x] 1. Edge cache
- [ ] 2. Origin shielding: request coalescing, stale-if-error
- [ ] 3. Multiple edges: consistent hashing, purge over Redis
- [ ] 4. Prometheus metrics and a Grafana dashboard
- [ ] 5. CI, load tests and a comparison with NGINX

## Tests

```
go test ./...
```
