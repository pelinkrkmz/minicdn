package edge

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

const maxTTL = 365 * 24 * time.Hour

// directives parses all Cache-Control headers into a lower-cased map.
func directives(h http.Header) map[string]string {
	out := make(map[string]string)
	for part := range strings.SplitSeq(strings.Join(h.Values("Cache-Control"), ","), ",") {
		name, value, _ := strings.Cut(strings.TrimSpace(part), "=")
		if name != "" {
			out[strings.ToLower(name)] = strings.Trim(value, `"`)
		}
	}
	return out
}

// canLookup reports whether a request may be answered from the shared cache.
// Client "no-cache" is deliberately ignored: otherwise any visitor could force
// traffic through to the origin.
func canLookup(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if r.ContentLength != 0 || r.Header.Get("Authorization") != "" || r.Header.Get("Upgrade") != "" {
		return false
	}
	_, noStore := directives(r.Header)["no-store"]
	return !noStore
}

// canStore reports whether the response to a request may fill the cache. HEAD
// has no body, and a Range response is only a fragment of the object.
func canStore(r *http.Request) bool {
	return canLookup(r) && r.Method == http.MethodGet && r.Header.Get("Range") == ""
}

// freshness returns how much longer a response may be served by a shared
// cache, and the age it already has. ttl <= 0 means "do not store".
// Precedence follows RFC 9111: s-maxage, then max-age, then Expires.
func freshness(resp *http.Response, now time.Time, defaultTTL time.Duration) (ttl, age time.Duration) {
	h := resp.Header
	if resp.StatusCode != http.StatusOK || h.Get("Set-Cookie") != "" || h.Get("Content-Encoding") != "" {
		return 0, 0
	}
	// We always ask the origin for an uncompressed body, so varying on
	// Accept-Encoding is harmless. Any other Vary needs per-variant keys.
	for v := range strings.SplitSeq(strings.Join(h.Values("Vary"), ","), ",") {
		if v = strings.TrimSpace(v); v != "" && !strings.EqualFold(v, "Accept-Encoding") {
			return 0, 0
		}
	}

	cc := directives(h)
	for _, d := range []string{"no-store", "private", "no-cache"} {
		if _, ok := cc[d]; ok {
			return 0, 0
		}
	}

	age = seconds(h.Get("Age"))
	if v, ok := cc["s-maxage"]; ok {
		return seconds(v) - age, age
	}
	if v, ok := cc["max-age"]; ok {
		return seconds(v) - age, age
	}
	if v := h.Get("Expires"); v != "" {
		expires, err := http.ParseTime(v)
		if err != nil {
			return 0, 0 // e.g. "Expires: 0" means already expired
		}
		date, err := http.ParseTime(h.Get("Date"))
		if err != nil {
			date = now
		}
		return min(expires.Sub(date), maxTTL) - age, age
	}
	return defaultTTL - age, age
}

// staleGrace returns how long past its expiry a response may still be served
// when the origin fails. RFC 9111 (section 4.2.4) forbids it for the directives
// below; otherwise stale-if-error (RFC 5861) overrides the default.
func staleGrace(h http.Header, defaultGrace time.Duration) time.Duration {
	cc := directives(h)
	for _, d := range []string{"must-revalidate", "proxy-revalidate", "s-maxage"} {
		if _, ok := cc[d]; ok {
			return 0
		}
	}
	if v, ok := cc["stale-if-error"]; ok {
		return seconds(v)
	}
	return defaultGrace
}

// isOriginFailure lists the statuses for which a stale copy is preferable.
func isOriginFailure(status int) bool {
	switch status {
	case http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// seconds parses a delta-seconds value; anything malformed counts as zero.
func seconds(s string) time.Duration {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return time.Duration(min(n, int64(maxTTL/time.Second))) * time.Second
}
