package rest

import (
	"context"
	"net"
	"net/http"
	"strings"
)

type clientIPKey struct{}

// clientIPMiddleware resolves the request's client IP once and stores it in
// the request context, where clientIP reads it. See resolveClientIP for the
// rules. It must wrap every handler that calls clientIP.
func clientIPMiddleware(trusted []*net.IPNet) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ip := resolveClientIP(r, trusted)
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), clientIPKey{}, ip)))
		})
	}
}

// clientIP returns the client IP resolved by clientIPMiddleware, or the TCP
// peer address when the middleware did not run.
func clientIP(r *http.Request) string {
	if ip, ok := r.Context().Value(clientIPKey{}).(string); ok {
		return ip
	}
	return peerIP(r)
}

// peerIP is the host part of r.RemoteAddr (all of it if it has no port).
func peerIP(r *http.Request) string {
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return ip
}

// resolveClientIP returns the client IP for r.
//
// Forwarding headers are honoured only when the TCP peer is a trusted proxy;
// otherwise the peer address is returned and any X-Forwarded-For or
// X-Real-IP sent by the caller is ignored, so it cannot spoof its address.
//
// From a trusted peer, X-Forwarded-For is walked right to left, skipping
// trusted proxies: the first untrusted hop is the client. Entries left of it
// were written by the client and are never used. A malformed entry stops the
// walk at the nearest trusted hop to its right. When every hop is trusted
// the leftmost is returned. Without X-Forwarded-For, a valid X-Real-IP is
// used.
func resolveClientIP(r *http.Request, trusted []*net.IPNet) string {
	peer := peerIP(r)
	if len(trusted) == 0 || !ipTrusted(peer, trusted) {
		return peer
	}

	var hops []string
	for _, v := range r.Header.Values("X-Forwarded-For") {
		for _, h := range strings.Split(v, ",") {
			hops = append(hops, strings.TrimSpace(h))
		}
	}
	if len(hops) > 0 {
		last := peer
		for i := len(hops) - 1; i >= 0; i-- {
			ip := parseHop(hops[i])
			if ip == nil {
				return last
			}
			last = ip.String()
			if !ipInNets(ip, trusted) {
				return last
			}
		}
		return last
	}

	if ip := parseHop(r.Header.Get("X-Real-IP")); ip != nil {
		return ip.String()
	}
	return peer
}

// parseHop parses a forwarding-header address: a bare IP, optionally with a
// port or IPv6 brackets.
func parseHop(s string) net.IP {
	s = strings.TrimSpace(s)
	if host, _, err := net.SplitHostPort(s); err == nil {
		s = host
	}
	s = strings.TrimSuffix(strings.TrimPrefix(s, "["), "]")
	return net.ParseIP(s)
}

func ipTrusted(s string, trusted []*net.IPNet) bool {
	ip := net.ParseIP(s)
	return ip != nil && ipInNets(ip, trusted)
}

func ipInNets(ip net.IP, nets []*net.IPNet) bool {
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}
