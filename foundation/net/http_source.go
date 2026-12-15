package net

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const defaultTrustedProxyDNSCacheTTL = 5 * time.Second

type trustedProxyDNSCacheEntry struct {
	addrs     []netip.Addr
	expiresAt time.Time
}

type trustedProxyDNSFlight struct {
	done  chan struct{}
	addrs []netip.Addr
}

// HTTPSource preserves the transport peer separately from the resolved caller.
// Kind is direct, trusted-proxy, or invalid-forwarded (peer fallback).
type HTTPSource struct {
	Address     string
	PeerAddress string
	Kind        string
}

type httpSourceKey struct{}

// HTTPSourceResolver trusts only explicitly configured prefixes or DNS peers.
// DNS names must belong to an operator-controlled service discovery namespace.
// Resolved proxy IPs are cached behind a short bounded TTL with shared in-flight
// coalescing so replacement proxies take effect quickly while preventing
// per-request DNS lookup storms; any resolution failure clears the cache and
// never leaves stale trust behind.
type HTTPSourceResolver struct {
	prefixes []netip.Prefix
	hosts    []string
	lookup   func(context.Context, string, string) ([]netip.Addr, error)
	dnsCache atomic.Pointer[trustedProxyDNSCacheEntry]
	lookupMu sync.Mutex
	inFlight *trustedProxyDNSFlight
	cacheTTL time.Duration
	now      func() time.Time
}

func NewHTTPSourceResolver(cidrs, hosts string) (*HTTPSourceResolver, error) {
	r := &HTTPSourceResolver{
		lookup:   net.DefaultResolver.LookupNetIP,
		cacheTTL: defaultTrustedProxyDNSCacheTTL,
		now:      time.Now,
	}
	for _, value := range strings.Split(cidrs, ",") {
		if value = strings.TrimSpace(value); value != "" {
			prefix, err := netip.ParsePrefix(value)
			if err != nil || prefix.Bits() == 0 {
				return nil, fmt.Errorf("invalid trusted proxy prefix %q", value)
			}
			r.prefixes = append(r.prefixes, prefix.Masked())
		}
	}
	for _, value := range strings.Split(hosts, ",") {
		if value = strings.TrimSpace(value); value == "" {
			continue
		}
		if len(value) > 253 || strings.ContainsAny(value, ":/\\ \t\r\n*") {
			return nil, fmt.Errorf("invalid trusted proxy hostname %q", value)
		}
		for _, label := range strings.Split(value, ".") {
			if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
				return nil, fmt.Errorf("invalid trusted proxy hostname %q", value)
			}
			for _, ch := range strings.ToLower(label) {
				if ch != '-' && (ch < 'a' || ch > 'z') && (ch < '0' || ch > '9') {
					return nil, fmt.Errorf("invalid trusted proxy hostname %q", value)
				}
			}
		}
		r.hosts = append(r.hosts, value)
	}
	return r, nil
}

func peerIP(value string) (netip.Addr, bool) {
	value = strings.TrimSpace(value)
	if host, _, err := net.SplitHostPort(value); err == nil {
		value = host
	}
	ip, err := netip.ParseAddr(value)
	return ip.Unmap(), err == nil && ip.Zone() == ""
}

func directHTTPSource(req *http.Request) HTTPSource {
	if req == nil {
		return HTTPSource{}
	}
	source := HTTPSource{PeerAddress: strings.TrimSpace(req.RemoteAddr), Kind: "direct"}
	if ip, ok := peerIP(source.PeerAddress); ok {
		source.Address = ip.String()
	}
	return source
}

func (r *HTTPSourceResolver) currentTime() time.Time {
	if r != nil && r.now != nil {
		return r.now()
	}
	return time.Now()
}

func (r *HTTPSourceResolver) ttl() time.Duration {
	if r != nil && r.cacheTTL > 0 {
		return r.cacheTTL
	}
	return defaultTrustedProxyDNSCacheTTL
}

func (r *HTTPSourceResolver) resolveTrustedHostIPs(ctx context.Context) []netip.Addr {
	if r == nil || len(r.hosts) == 0 || r.lookup == nil {
		return nil
	}
	ttl := r.ttl()
	if snap := r.dnsCache.Load(); snap != nil && r.currentTime().Before(snap.expiresAt) {
		return snap.addrs
	}

	r.lookupMu.Lock()
	if snap := r.dnsCache.Load(); snap != nil && r.currentTime().Before(snap.expiresAt) {
		r.lookupMu.Unlock()
		return snap.addrs
	}
	flight := r.inFlight
	if flight == nil {
		flight = &trustedProxyDNSFlight{done: make(chan struct{})}
		r.inFlight = flight
		r.lookupMu.Unlock()

		baseCtx := context.Background()
		if ctx != nil {
			baseCtx = context.WithoutCancel(ctx)
		}
		go func(f *trustedProxyDNSFlight) {
			defer func() {
				r.lookupMu.Lock()
				if r.inFlight == f {
					r.inFlight = nil
				}
				r.lookupMu.Unlock()
				close(f.done)
			}()

			lookupCtx, cancel := context.WithTimeout(baseCtx, 500*time.Millisecond)
			defer cancel()

			var resolved []netip.Addr
			anyErr := false
			for _, host := range r.hosts {
				addresses, err := r.lookup(lookupCtx, "ip", host)
				if err != nil {
					anyErr = true
					continue
				}
				for _, address := range addresses {
					resolved = append(resolved, address.Unmap())
				}
			}
			if anyErr {
				// Fail-closed: never cache partial or failed lookups and never keep stale IPs.
				r.dnsCache.Store(nil)
			} else {
				r.dnsCache.Store(&trustedProxyDNSCacheEntry{
					addrs:     resolved,
					expiresAt: r.currentTime().Add(ttl),
				})
			}
			f.addrs = resolved
		}(flight)
	} else {
		r.lookupMu.Unlock()
	}

	if ctx != nil {
		select {
		case <-ctx.Done():
			return nil
		case <-flight.done:
			return flight.addrs
		}
	}
	<-flight.done
	return flight.addrs
}

func (r *HTTPSourceResolver) Resolve(req *http.Request) HTTPSource {
	source := directHTTPSource(req)
	if r == nil || source.Address == "" {
		return source
	}
	values := req.Header.Values("X-Forwarded-For")
	if len(values) == 0 {
		return source
	}
	peer := netip.MustParseAddr(source.Address)
	// Resolve names lazily, at most once per request, via short-TTL coalesced cache.
	var resolved []netip.Addr
	lookedUp := false
	trusted := func(ip netip.Addr) bool {
		for _, prefix := range r.prefixes {
			if prefix.Contains(ip) {
				return true
			}
		}
		if !lookedUp {
			lookedUp = true
			resolved = r.resolveTrustedHostIPs(req.Context())
		}
		for _, address := range resolved {
			if address == ip {
				return true
			}
		}
		return false
	}
	if !trusted(peer) {
		return source
	}
	invalid := func() HTTPSource { source.Kind = "invalid-forwarded"; return source }
	if len(values) == 1 && strings.IndexByte(values[0], ',') < 0 {
		raw := values[0]
		if len(raw) > 4096 {
			return invalid()
		}
		ip, err := netip.ParseAddr(strings.TrimSpace(raw))
		if err != nil || ip.Zone() != "" {
			return invalid()
		}
		unmapped := ip.Unmap()
		source.Address = unmapped.String()
		source.Kind = "trusted-proxy"
		return source
	}
	chain := strings.Join(values, ",")
	parts := strings.Split(chain, ",")
	if len(chain) > 4096 || len(parts) > 32 {
		return invalid()
	}
	addresses := make([]netip.Addr, len(parts))
	for i, part := range parts {
		ip, err := netip.ParseAddr(strings.TrimSpace(part))
		if err != nil || ip.Zone() != "" {
			return invalid()
		}
		addresses[i] = ip.Unmap()
	}
	for i := len(addresses) - 1; i >= 0; i-- {
		source.Address = addresses[i].String()
		if !trusted(addresses[i]) {
			break
		}
	}
	source.Kind = "trusted-proxy"
	return source
}

func HTTPSourceFromContext(ctx context.Context) (HTTPSource, bool) {
	if ctx == nil {
		return HTTPSource{}, false
	}
	source, ok := ctx.Value(httpSourceKey{}).(HTTPSource)
	return source, ok
}

// RequestHTTPSource uses only server-bound metadata, otherwise the socket peer.
func RequestHTTPSource(req *http.Request) HTTPSource {
	if req == nil {
		return HTTPSource{}
	}
	if source, ok := HTTPSourceFromContext(req.Context()); ok {
		return source
	}
	return directHTTPSource(req)
}

func (r *HTTPSourceResolver) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		source := r.Resolve(req)
		next.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), httpSourceKey{}, source)))
	})
}

// SetHTTPSourceHeaders discards caller-provided alternatives and propagates
// only metadata bound by an ingress resolver, never a raw request header.
func SetHTTPSourceHeaders(headers http.Header, ctx context.Context) {
	for _, name := range []string{"Forwarded", "X-Forwarded-For", "X-Real-IP"} {
		headers.Del(name)
	}
	if source, ok := HTTPSourceFromContext(ctx); ok && source.Address != "" {
		headers.Set("X-Forwarded-For", source.Address)
	}
}
