package main

import (
	"net"
	"net/http"
	"net/netip"
	"sync"
	"time"
)

// How many sandboxes one visitor may hold at once, so one person can't take every slot.
// Traefik's per-visitor rate limit covers request floods.
const guestMaxPerClient = 2

// clientIP is the visitor's address, the key for the per-visitor sandbox limit.
// Cloudflare sets CF-Connecting-IP and replaces whatever the client sent.
// X-Forwarded-For is ignored, because a client can send its own.
func clientIP(r *http.Request) string {
	if addr, err := netip.ParseAddr(r.Header.Get("CF-Connecting-IP")); err == nil {
		addr = addr.Unmap().WithZone("")
		if addr.Is6() {
			// One IPv6 visitor holds a whole /64, so the limit counts the network.
			if prefix, err := addr.Prefix(64); err == nil {
				return prefix.String()
			}
		}
		return addr.String()
	}
	// No Cloudflare header means a caller inside the cluster, or local dev.
	// They all share the socket peer's count.
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// rateLimiter counts events per key inside a sliding window.
// The zero value counts every key as full, so a limiter left unset fails closed.
type rateLimiter struct {
	limit  int
	window time.Duration

	mu    sync.Mutex
	hits  map[string][]time.Time
	swept time.Time
}

// full reports whether key is at its limit. Asking records nothing.
func (l *rateLimiter) full(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.recent(key, time.Now())) >= l.limit
}

// add records an event for key. Callers add only work that succeeded.
func (l *rateLimiter) add(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	l.hits[key] = append(l.recent(key, now), now)
}

// recent returns key's events inside the window. The caller holds mu.
func (l *rateLimiter) recent(key string, now time.Time) []time.Time {
	if l.hits == nil {
		l.hits = map[string][]time.Time{}
	}
	// Once a window, drop every key that has gone quiet, so the map stays small.
	if now.Sub(l.swept) > l.window {
		for k, h := range l.hits {
			if now.Sub(h[len(h)-1]) > l.window {
				delete(l.hits, k)
			}
		}
		l.swept = now
	}
	h := l.hits[key]
	for len(h) > 0 && now.Sub(h[0]) > l.window {
		h = h[1:]
	}
	if len(h) == 0 {
		delete(l.hits, key)
		return nil
	}
	l.hits[key] = h
	return h
}
