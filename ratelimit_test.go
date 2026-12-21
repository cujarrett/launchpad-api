package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestClientIP(t *testing.T) {
	cases := map[string]struct {
		cf, xff, remote string
		want            string
	}{
		"cloudflare header wins":         {cf: "203.0.113.7", remote: "10.0.0.1:4000", want: "203.0.113.7"},
		"x-forwarded-for is ignored":     {cf: "203.0.113.7", xff: "198.51.100.9", remote: "10.0.0.1:4000", want: "203.0.113.7"},
		"x-forwarded-for alone is no id": {xff: "198.51.100.9", remote: "10.0.0.1:4000", want: "10.0.0.1"},
		"ipv6 counts the /64":            {cf: "2001:db8:1:2:aaaa:bbbb:cccc:dddd", remote: "10.0.0.1:4000", want: "2001:db8:1:2::/64"},
		"ipv4 in ipv6 is the ipv4":       {cf: "::ffff:203.0.113.7", remote: "10.0.0.1:4000", want: "203.0.113.7"},
		"a zone is dropped":              {cf: "fe80::1%anything-a-client-likes", remote: "10.0.0.1:4000", want: "fe80::/64"},
		"junk falls back to the peer":    {cf: "not-an-ip", remote: "10.0.0.1:4000", want: "10.0.0.1"},
		"no header is the peer":          {remote: "[::1]:4000", want: "::1"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = tc.remote
			if tc.cf != "" {
				r.Header.Set("CF-Connecting-IP", tc.cf)
			}
			if tc.xff != "" {
				r.Header.Set("X-Forwarded-For", tc.xff)
			}
			if got := clientIP(r); got != tc.want {
				t.Fatalf("clientIP = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRateLimiter_ZeroValueAllowsNothing(t *testing.T) {
	var l rateLimiter
	if !l.full("a") {
		t.Fatal("an unset limiter let an event through")
	}
}

func TestRateLimiter_FullCountsOnlyWhatWasAdded(t *testing.T) {
	l := rateLimiter{limit: 1, window: time.Hour}
	for range 2 {
		if l.full("a") {
			t.Fatal("asking whether a key is full counted as an event")
		}
	}
	l.add("a")
	if !l.full("a") {
		t.Fatal("the key is at its limit but not full")
	}
}

func TestRateLimiter_FreesAfterTheWindowAndForgetsQuietKeys(t *testing.T) {
	l := rateLimiter{limit: 1, window: 10 * time.Millisecond}
	l.add("a")
	l.add("b")
	time.Sleep(30 * time.Millisecond)
	if l.full("a") {
		t.Fatal("still refused after the window passed")
	}
	if _, kept := l.hits["b"]; kept {
		t.Fatal("a key with no recent events was kept")
	}
}
