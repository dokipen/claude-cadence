package rest

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dokipen/claude-cadence/services/agent-hub/internal/config"
)

func mustTrusted(t *testing.T, entries ...string) []*net.IPNet {
	t.Helper()
	nets, err := config.ParseTrustedProxies(entries)
	if err != nil {
		t.Fatal(err)
	}
	return nets
}

func TestResolveClientIP(t *testing.T) {
	trusted := mustTrusted(t, "10.0.0.1", "192.168.50.0/24", "fd00::/8")

	for _, tc := range []struct {
		name    string
		trusted []*net.IPNet
		remote  string
		xff     []string
		realIP  string
		want    string
	}{
		{name: "no trusted proxies, headers ignored", remote: "10.0.0.1:5000", xff: []string{"203.0.113.9"}, realIP: "203.0.113.8", want: "10.0.0.1"},
		{name: "untrusted peer cannot spoof via XFF", trusted: trusted, remote: "198.51.100.7:5000", xff: []string{"203.0.113.9"}, want: "198.51.100.7"},
		{name: "untrusted peer cannot spoof via X-Real-IP", trusted: trusted, remote: "198.51.100.7:5000", realIP: "203.0.113.9", want: "198.51.100.7"},
		{name: "trusted peer, single hop", trusted: trusted, remote: "10.0.0.1:5000", xff: []string{"203.0.113.9"}, want: "203.0.113.9"},
		{name: "trusted peer, client-supplied left entries ignored", trusted: trusted, remote: "10.0.0.1:5000", xff: []string{"1.2.3.4, 203.0.113.9"}, want: "203.0.113.9"},
		{name: "trusted chain skipped to rightmost untrusted", trusted: trusted, remote: "10.0.0.1:5000", xff: []string{"1.2.3.4, 203.0.113.9, 192.168.50.20"}, want: "203.0.113.9"},
		{name: "multiple XFF header lines joined", trusted: trusted, remote: "10.0.0.1:5000", xff: []string{"1.2.3.4", "203.0.113.9, 192.168.50.20"}, want: "203.0.113.9"},
		{name: "all hops trusted returns leftmost", trusted: trusted, remote: "10.0.0.1:5000", xff: []string{"192.168.50.3, 192.168.50.4"}, want: "192.168.50.3"},
		{name: "malformed rightmost falls back to peer", trusted: trusted, remote: "10.0.0.1:5000", xff: []string{"203.0.113.9, garbage"}, want: "10.0.0.1"},
		{name: "malformed behind trusted hop stops at that hop", trusted: trusted, remote: "10.0.0.1:5000", xff: []string{"garbage, 192.168.50.20"}, want: "192.168.50.20"},
		{name: "empty XFF entry is malformed", trusted: trusted, remote: "10.0.0.1:5000", xff: []string{"203.0.113.9, "}, want: "10.0.0.1"},
		{name: "hop with port", trusted: trusted, remote: "10.0.0.1:5000", xff: []string{"203.0.113.9:4444"}, want: "203.0.113.9"},
		{name: "IPv6 hop", trusted: trusted, remote: "[fd00::1]:5000", xff: []string{"2001:db8::5"}, want: "2001:db8::5"},
		{name: "bracketed IPv6 hop with port", trusted: trusted, remote: "10.0.0.1:5000", xff: []string{"[2001:db8::5]:4444"}, want: "2001:db8::5"},
		{name: "X-Real-IP from trusted peer", trusted: trusted, remote: "10.0.0.1:5000", realIP: "203.0.113.9", want: "203.0.113.9"},
		{name: "invalid X-Real-IP falls back to peer", trusted: trusted, remote: "10.0.0.1:5000", realIP: "not-an-ip", want: "10.0.0.1"},
		{name: "XFF preferred over X-Real-IP", trusted: trusted, remote: "10.0.0.1:5000", xff: []string{"203.0.113.9"}, realIP: "203.0.113.8", want: "203.0.113.9"},
		{name: "trusted peer without headers", trusted: trusted, remote: "10.0.0.1:5000", want: "10.0.0.1"},
		{name: "IPv4-mapped IPv6 peer is trusted", trusted: trusted, remote: "[::ffff:10.0.0.1]:5000", xff: []string{"203.0.113.9"}, want: "203.0.113.9"},
		{name: "IPv4-mapped IPv6 trusted hop skipped", trusted: trusted, remote: "10.0.0.1:5000", xff: []string{"203.0.113.9, ::ffff:192.168.50.20"}, want: "203.0.113.9"},
		{name: "whitespace-only XFF falls back to peer", trusted: trusted, remote: "10.0.0.1:5000", xff: []string{"   "}, want: "10.0.0.1"},
		{name: "trusted CIDR with host bits", trusted: mustTrusted(t, "10.0.0.5/8"), remote: "10.9.9.9:5000", xff: []string{"203.0.113.9"}, want: "203.0.113.9"},
		{name: "bare IPv6 peer without port", trusted: trusted, remote: "fd00::1", xff: []string{"203.0.113.9"}, want: "203.0.113.9"},
		{name: "RemoteAddr without port", trusted: trusted, remote: "198.51.100.7", xff: []string{"203.0.113.9"}, want: "198.51.100.7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = tc.remote
			for _, v := range tc.xff {
				r.Header.Add("X-Forwarded-For", v)
			}
			if tc.realIP != "" {
				r.Header.Set("X-Real-IP", tc.realIP)
			}
			if got := resolveClientIP(r, tc.trusted); got != tc.want {
				t.Errorf("resolveClientIP = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestClientIP_FallsBackToPeerWithoutMiddleware(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "10.0.0.1:5000"
	r.Header.Set("X-Forwarded-For", "203.0.113.9")
	if got := clientIP(r); got != "10.0.0.1" {
		t.Errorf("clientIP = %q, want peer 10.0.0.1", got)
	}
}

// Behind a trusted proxy, callers get separate rate-limit buckets; from an
// untrusted peer, rotating X-Forwarded-For does not escape the peer's bucket.
func TestRateLimiter_UsesResolvedClientIP(t *testing.T) {
	trusted := mustTrusted(t, "10.0.0.1")
	limit := rateLimiter(config.RateLimitConfig{RequestsPerSecond: 0.001, Burst: 1})
	h := clientIPMiddleware(trusted)(limit(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})))

	do := func(remote, xff string) int {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = remote
		r.Header.Set("X-Forwarded-For", xff)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code
	}

	// Two clients behind the trusted proxy: distinct buckets.
	if c := do("10.0.0.1:1", "203.0.113.9"); c != http.StatusOK {
		t.Fatalf("client A first request: %d", c)
	}
	if c := do("10.0.0.1:2", "198.51.100.9"); c != http.StatusOK {
		t.Fatalf("client B first request: %d, want its own bucket", c)
	}
	if c := do("10.0.0.1:3", "203.0.113.9"); c != http.StatusTooManyRequests {
		t.Fatalf("client A second request: %d, want 429", c)
	}

	// Untrusted peer: spoofed headers are ignored, so a new XFF value does
	// not grant a fresh bucket.
	if c := do("172.16.5.5:1", "1.1.1.1"); c != http.StatusOK {
		t.Fatalf("untrusted first request: %d", c)
	}
	if c := do("172.16.5.5:2", "8.8.8.8"); c != http.StatusTooManyRequests {
		t.Fatalf("untrusted spoofed request: %d, want 429", c)
	}
}
