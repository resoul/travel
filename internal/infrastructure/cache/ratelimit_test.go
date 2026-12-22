package cache

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestRateLimitedTransport_PerHostSpacing(t *testing.T) {
	lockDir := t.TempDir()
	var calls atomic.Int32

	base := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewBufferString("ok")),
		}, nil
	})

	rt := NewRateLimitedTransportWithConfig(base, RateLimitConfig{
		LockDir:         lockDir,
		DefaultInterval: 60 * time.Millisecond,
		MaxRetries:      0,
		BaseBackoff:     50 * time.Millisecond,
		JitterFraction:  0,
	})

	start := time.Now()
	for i := 0; i < 3; i++ {
		req, _ := http.NewRequest(http.MethodGet, "https://api.example.com/search", nil)
		resp, err := rt.RoundTrip(req)
		if err != nil {
			t.Fatalf("unexpected error on call %d: %v", i, err)
		}
		_ = resp.Body.Close()
	}
	elapsed := time.Since(start)

	if calls.Load() != 3 {
		t.Fatalf("expected 3 calls, got %d", calls.Load())
	}
	if elapsed < 110*time.Millisecond {
		t.Fatalf("expected >= 110ms for 3 spaced requests, got %v", elapsed)
	}
}

func TestRateLimitedTransport_Retry503And429WithPostBody(t *testing.T) {
	lockDir := t.TempDir()
	var attempts atomic.Int32

	base := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		n := attempts.Add(1)
		body, _ := io.ReadAll(req.Body)
		if string(body) != `{"origin":"BCN"}` {
			t.Fatalf("attempt %d lost request body: %q", n, string(body))
		}
		switch n {
		case 1:
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     make(http.Header),
				Body:       io.NopCloser(bytes.NewBufferString("busy")),
			}, nil
		case 2:
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     make(http.Header),
				Body:       io.NopCloser(bytes.NewBufferString("rate limited")),
			}, nil
		default:
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(bytes.NewBufferString("ok")),
			}, nil
		}
	})

	rt := NewRateLimitedTransportWithConfig(base, RateLimitConfig{
		LockDir:         lockDir,
		DefaultInterval: 0,
		MaxRetries:      3,
		BaseBackoff:     10 * time.Millisecond,
		JitterFraction:  0,
	})

	payload := []byte(`{"origin":"BCN"}`)
	req, _ := http.NewRequest(http.MethodPost, "https://be.wizzair.com/search", bytes.NewReader(payload))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(payload)), nil
	}

	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK after retries, got %d", resp.StatusCode)
	}
	if attempts.Load() != 3 {
		t.Fatalf("expected 3 attempts, got %d", attempts.Load())
	}
}

func TestRateLimitedTransport_ContextCancel(t *testing.T) {
	lockDir := t.TempDir()
	base := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewBufferString("ok")),
		}, nil
	})

	rt := NewRateLimitedTransportWithConfig(base, RateLimitConfig{
		LockDir:         lockDir,
		DefaultInterval: 500 * time.Millisecond,
		MaxRetries:      0,
		BaseBackoff:     50 * time.Millisecond,
		JitterFraction:  0,
	})

	// First request consumes immediate slot and reserves +500ms.
	req1, _ := http.NewRequest(http.MethodGet, "https://api.example.com/1", nil)
	resp1, err := rt.RoundTrip(req1)
	if err != nil {
		t.Fatalf("first request failed: %v", err)
	}
	_ = resp1.Body.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	req2, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.example.com/2", nil)
	if _, err := rt.RoundTrip(req2); err == nil {
		t.Fatal("expected context deadline exceeded error, got nil")
	}
}

func TestCachedTransport_CachesPostByBody(t *testing.T) {
	cacheDir := t.TempDir()
	fc, err := NewFileCache(cacheDir, time.Hour)
	if err != nil {
		t.Fatalf("NewFileCache failed: %v", err)
	}

	var backendCalls atomic.Int32
	base := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		backendCalls.Add(1)
		b, _ := io.ReadAll(r.Body)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader(b)),
		}, nil
	})

	tr := NewCachedTransport(base, fc, time.Hour)
	client := &http.Client{Transport: tr}
	targetURL := "https://be.wizzair.com/api/search"

	// 1st POST with body A -> MISS
	resp1, err := client.Post(targetURL, "application/json", bytes.NewBufferString(`{"q":"A"}`))
	if err != nil {
		t.Fatalf("post 1 failed: %v", err)
	}
	_ = resp1.Body.Close()
	if resp1.Header.Get("X-Cache") != "MISS" {
		t.Fatalf("expected X-Cache=MISS, got %q", resp1.Header.Get("X-Cache"))
	}

	// 2nd POST with body A -> HIT
	resp2, err := client.Post(targetURL, "application/json", bytes.NewBufferString(`{"q":"A"}`))
	if err != nil {
		t.Fatalf("post 2 failed: %v", err)
	}
	b2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if resp2.Header.Get("X-Cache") != "HIT" || string(b2) != `{"q":"A"}` {
		t.Fatalf("expected X-Cache=HIT with body A, got %q / %q", resp2.Header.Get("X-Cache"), string(b2))
	}

	// 3rd POST with body B -> MISS
	resp3, err := client.Post(targetURL, "application/json", bytes.NewBufferString(`{"q":"B"}`))
	if err != nil {
		t.Fatalf("post 3 failed: %v", err)
	}
	_ = resp3.Body.Close()
	if resp3.Header.Get("X-Cache") != "MISS" {
		t.Fatalf("expected X-Cache=MISS for body B, got %q", resp3.Header.Get("X-Cache"))
	}

	if backendCalls.Load() != 2 {
		t.Fatalf("expected 2 backend calls, got %d", backendCalls.Load())
	}
}
