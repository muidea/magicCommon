package session

import (
	"net/http"
	"sync/atomic"
	"testing"
)

type spyIdleCloseRoundTripper struct {
	closeIdleCalls atomic.Int32
}

func (s *spyIdleCloseRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
}

func (s *spyIdleCloseRoundTripper) CloseIdleConnections() {
	s.closeIdleCalls.Add(1)
}

func TestNewBaseClientWithHTTPClient(t *testing.T) {
	rt := &spyIdleCloseRoundTripper{}
	customClient := &http.Client{Transport: rt}
	client := NewBaseClientWithHTTPClient("http://example.com", customClient)
	if client.GetHTTPClient() != customClient {
		t.Fatalf("expected custom http client to be preserved")
	}

	cloned := client.Clone()
	cloned.Release()
	client.Release()
	if rt.closeIdleCalls.Load() != 0 {
		t.Fatalf("expected shared injected http client not to close idle connections on Release, got %d", rt.closeIdleCalls.Load())
	}

	fallback := NewBaseClientWithHTTPClient("http://example.com", nil)
	if fallback.GetHTTPClient() == nil {
		t.Fatalf("expected non-nil fallback http client")
	}
	fallbackRT := &spyIdleCloseRoundTripper{}
	fallback.GetHTTPClient().Transport = fallbackRT
	fallbackClone := fallback.Clone()
	fallbackClone.Release()
	if fallbackRT.closeIdleCalls.Load() != 0 {
		t.Fatalf("expected cloned handle not to close idle connections on Release, got %d", fallbackRT.closeIdleCalls.Load())
	}
	fallback.Release()
	if fallbackRT.closeIdleCalls.Load() != 1 {
		t.Fatalf("expected owned fallback client Release to close idle connections once, got %d", fallbackRT.closeIdleCalls.Load())
	}
}
