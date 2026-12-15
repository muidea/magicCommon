package net

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestHTTPSourceTrustBoundary(t *testing.T) {
	r, err := NewHTTPSourceResolver("192.0.2.0/24,::1/128", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, peer, chain, address, kind string }{
		{"direct spoof", "198.51.100.4:82", "203.0.113.1", "198.51.100.4", "direct"},
		{"multi hop and left spoof", "192.0.2.2:82", "198.51.100.99, 203.0.113.4,192.0.2.3", "203.0.113.4", "trusted-proxy"},
		{"IPv6", "[::1]:82", "2001:db8::4", "2001:db8::4", "trusted-proxy"},
		{"mapped", "[::ffff:192.0.2.2]:82", "::ffff:203.0.113.4", "203.0.113.4", "trusted-proxy"},
		{"invalid", "192.0.2.2:82", "garbage", "192.0.2.2", "invalid-forwarded"},
		{"oversized", "192.0.2.2:82", strings.Repeat("203.0.113.4,", 33), "192.0.2.2", "invalid-forwarded"},
		{"missing", "192.0.2.2:82", "", "192.0.2.2", "direct"},
		{"zoned", "192.0.2.2:82", "fe80::1%eth0", "192.0.2.2", "invalid-forwarded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/", nil)
			req.RemoteAddr = tc.peer
			if tc.chain != "" {
				req.Header.Set("X-Forwarded-For", tc.chain)
			}
			req.Header.Set("X-Real-IP", "203.0.113.99")
			source := r.Resolve(req)
			if source.Address != tc.address || source.Kind != tc.kind || source.PeerAddress != tc.peer {
				t.Fatalf("source=%+v", source)
			}
		})
	}
}

func TestHTTPSourceDNSReplacementAndFailureDoNotLeaveStaleTrust(t *testing.T) {
	r, err := NewHTTPSourceResolver("", "proxy.internal")
	if err != nil {
		t.Fatal(err)
	}
	curTime := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return curTime }
	current := "192.0.2.1"
	r.lookup = func(context.Context, string, string) ([]netip.Addr, error) {
		if current == "" {
			return nil, errors.New("unavailable")
		}
		return []netip.Addr{netip.MustParseAddr(current)}, nil
	}
	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "192.0.2.1:82"
	req.Header.Set("X-Forwarded-For", "203.0.113.4")
	if r.Resolve(req).Address != "203.0.113.4" {
		t.Fatal("current proxy not trusted")
	}
	for _, replacement := range []string{"192.0.2.2", ""} {
		curTime = curTime.Add(r.cacheTTL + time.Second)
		current = replacement
		if r.Resolve(req).Address != "192.0.2.1" {
			t.Fatal("stale or failed DNS granted trust")
		}
	}
}

func TestHTTPSourceDNSCacheCoalescingAndFailureNeverCachesStale(t *testing.T) {
	r, err := NewHTTPSourceResolver("", "proxy.internal")
	if err != nil {
		t.Fatal(err)
	}
	var curNano atomic.Int64
	baseTime := time.Date(2026, 12, 15, 9, 30, 0, 0, time.UTC)
	curNano.Store(baseTime.UnixNano())
	r.now = func() time.Time { return time.Unix(0, curNano.Load()) }

	var lookupCalls atomic.Int32
	var failLookup atomic.Bool
	r.lookup = func(context.Context, string, string) ([]netip.Addr, error) {
		lookupCalls.Add(1)
		if failLookup.Load() {
			return nil, errors.New("dns failure")
		}
		return []netip.Addr{netip.MustParseAddr("192.0.2.1")}, nil
	}

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest("GET", "/", nil)
			req.RemoteAddr = "192.0.2.1:82"
			req.Header.Set("X-Forwarded-For", "203.0.113.4")
			if got := r.Resolve(req); got.Address != "203.0.113.4" || got.Kind != "trusted-proxy" {
				t.Errorf("unexpected resolved source: %+v", got)
			}
		}()
	}
	wg.Wait()
	if calls := lookupCalls.Load(); calls != 1 {
		t.Fatalf("expected concurrent Resolve calls within TTL to coalesce to 1 lookup, got %d", calls)
	}

	// Advance past TTL and inject DNS failure: concurrent failures coalesce to 1 lookup and leave nil cache entry.
	failLookup.Store(true)
	lookupCalls.Store(0)
	curNano.Store(baseTime.Add(r.cacheTTL + time.Millisecond).UnixNano())
	var startedOnce sync.Once
	started := make(chan struct{})
	release := make(chan struct{})
	r.lookup = func(ctx context.Context, netw, host string) ([]netip.Addr, error) {
		lookupCalls.Add(1)
		startedOnce.Do(func() { close(started) })
		<-release
		return nil, errors.New("dns failure")
	}
	var failWG sync.WaitGroup
	for i := 0; i < 8; i++ {
		failWG.Add(1)
		go func() {
			defer failWG.Done()
			req := httptest.NewRequest("GET", "/", nil)
			req.RemoteAddr = "192.0.2.1:82"
			req.Header.Set("X-Forwarded-For", "203.0.113.4")
			if got := r.Resolve(req); got.Address != "192.0.2.1" || got.Kind != "direct" {
				t.Errorf("expected fail-closed direct fallback on DNS error, got %+v", got)
			}
		}()
	}
	<-started
	time.Sleep(15 * time.Millisecond)
	close(release)
	failWG.Wait()
	if calls := lookupCalls.Load(); calls != 1 {
		t.Fatalf("expected concurrent failing DNS lookups to coalesce into 1 flight, got %d", calls)
	}
	if r.dnsCache.Load() != nil {
		t.Fatalf("expected failed DNS lookup to leave nil cache entry")
	}

	// Verify canceled request context returns immediately without waiting on blocked DNS lookup.
	var slowStartOnce sync.Once
	slowStart := make(chan struct{})
	slowRelease := make(chan struct{})
	r.lookup = func(context.Context, string, string) ([]netip.Addr, error) {
		slowStartOnce.Do(func() { close(slowStart) })
		<-slowRelease
		return []netip.Addr{netip.MustParseAddr("192.0.2.1")}, nil
	}
	cancelCtx, cancel := context.WithCancel(context.Background())
	reqCanceled := httptest.NewRequest("GET", "/", nil).WithContext(cancelCtx)
	reqCanceled.RemoteAddr = "192.0.2.1:82"
	reqCanceled.Header.Set("X-Forwarded-For", "203.0.113.4")
	go func() {
		<-slowStart
		cancel()
	}()
	doneCanceled := make(chan HTTPSource, 1)
	go func() {
		doneCanceled <- r.Resolve(reqCanceled)
	}()
	select {
	case got := <-doneCanceled:
		if got.Address != "192.0.2.1" || got.Kind != "direct" {
			t.Fatalf("expected canceled caller to fall back fail-closed to direct, got %+v", got)
		}
	case <-time.After(2 * time.Second):
		close(slowRelease)
		t.Fatal("canceled Resolve blocked waiting for slow DNS lookup")
	}
	close(slowRelease)
}

func TestHTTPSourceMiddlewareAndPropagationIgnoreUnboundHeaders(t *testing.T) {
	r, _ := NewHTTPSourceResolver("192.0.2.1/32", "")
	for _, address := range []string{"203.0.113.4", "198.51.100.4"} {
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = "192.0.2.1:82"
		req.Header.Set("X-Forwarded-For", address)
		r.Middleware(http.HandlerFunc(func(_ http.ResponseWriter, bound *http.Request) {
			headers := http.Header{"Forwarded": {"for=forged"}, "X-Real-Ip": {"forged"}, "X-Forwarded-For": {"forged"}}
			SetHTTPSourceHeaders(headers, bound.Context())
			if GetHTTPRemoteAddress(bound) != address || headers.Get("X-Forwarded-For") != address || headers.Get("Forwarded") != "" || headers.Get("X-Real-IP") != "" {
				t.Fatal("source changed or spoof retained")
			}
		})).ServeHTTP(httptest.NewRecorder(), req)
		if GetHTTPRemoteAddress(req) != "192.0.2.1" {
			t.Fatal("unbound request trusted forwarding")
		}
	}
	headers := http.Header{"X-Forwarded-For": {"forged"}}
	SetHTTPSourceHeaders(headers, context.Background())
	if headers.Get("X-Forwarded-For") != "" {
		t.Fatal("background call inherited origin")
	}
}

func TestHTTPSourceRejectsUnsafeProxyConfiguration(t *testing.T) {
	for _, tc := range [][2]string{{"0.0.0.0/0", ""}, {"::/0", ""}, {"garbage", ""}, {"", "*"}, {"", "proxy:8080"}, {"", "proxy/evil"}} {
		if _, err := NewHTTPSourceResolver(tc[0], tc[1]); err == nil {
			t.Fatalf("accepted %v", tc)
		}
	}
}
