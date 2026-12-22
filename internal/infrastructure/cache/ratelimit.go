package cache

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	defaultRateLimitInterval = 350 * time.Millisecond
	defaultMaxRetries        = 3
	defaultBaseBackoff       = 2 * time.Second
)

// hostIntervals defines conservative minimum spacing between requests to known rate-sensitive providers.
var hostIntervals = map[string]time.Duration{
	"wizzair.com":   1200 * time.Millisecond,
	"ryanair.com":   350 * time.Millisecond,
	"flixbus.com":   400 * time.Millisecond,
	"volotea.com":   500 * time.Millisecond,
	"vueling.com":   1000 * time.Millisecond,
	"flyone.eu":     500 * time.Millisecond,
	"flytap.com":    500 * time.Millisecond,
	"airbaltic.com": 500 * time.Millisecond,
}

// RateLimitConfig configures per-host rate limiting and retry behavior.
type RateLimitConfig struct {
	LockDir         string
	DefaultInterval time.Duration
	MaxRetries      int
	BaseBackoff     time.Duration
	JitterFraction  float64
}

// RateLimitedTransport wraps an http.RoundTripper with cross-process per-host rate limiting
// and exponential backoff retries on HTTP 429 and 503 responses.
type RateLimitedTransport struct {
	base            http.RoundTripper
	lockDir         string
	defaultInterval time.Duration
	maxRetries      int
	baseBackoff     time.Duration
	jitterFraction  float64

	mu        sync.Mutex
	inMemNext map[string]time.Time
}

// NewRateLimitedTransport creates a RateLimitedTransport using default settings and optional lock directory.
// Set TRAVEL_RATE_LIMIT_MS env var to override the default interval in milliseconds (0 disables waiting).
func NewRateLimitedTransport(base http.RoundTripper, lockDir string) *RateLimitedTransport {
	interval := defaultRateLimitInterval
	if raw := strings.TrimSpace(os.Getenv("TRAVEL_RATE_LIMIT_MS")); raw != "" {
		if ms, err := strconv.Atoi(raw); err == nil && ms >= 0 {
			interval = time.Duration(ms) * time.Millisecond
		}
	}

	return NewRateLimitedTransportWithConfig(base, RateLimitConfig{
		LockDir:         lockDir,
		DefaultInterval: interval,
		MaxRetries:      defaultMaxRetries,
		BaseBackoff:     defaultBaseBackoff,
		JitterFraction:  0.2,
	})
}

// NewRateLimitedTransportWithConfig creates a RateLimitedTransport with explicit configuration.
func NewRateLimitedTransportWithConfig(base http.RoundTripper, cfg RateLimitConfig) *RateLimitedTransport {
	if base == nil {
		base = http.DefaultTransport
	}
	if cfg.MaxRetries < 0 {
		cfg.MaxRetries = 0
	}
	if cfg.BaseBackoff <= 0 {
		cfg.BaseBackoff = defaultBaseBackoff
	}
	if cfg.LockDir != "" {
		_ = os.MkdirAll(cfg.LockDir, 0o755)
	}

	return &RateLimitedTransport{
		base:            base,
		lockDir:         cfg.LockDir,
		defaultInterval: cfg.DefaultInterval,
		maxRetries:      cfg.MaxRetries,
		baseBackoff:     cfg.BaseBackoff,
		jitterFraction:  cfg.JitterFraction,
		inMemNext:       make(map[string]time.Time),
	}
}

// RoundTrip enforces per-host rate limiting and retries transient 429/503 responses.
func (t *RateLimitedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	host := strings.ToLower(req.URL.Hostname())
	interval := t.intervalForHost(host)

	var resp *http.Response
	var err error

	for attempt := 0; attempt <= t.maxRetries; attempt++ {
		if err := t.waitSlot(req.Context(), host, interval); err != nil {
			return nil, err
		}

		// Restore body before retry if needed.
		if attempt > 0 && req.GetBody != nil {
			body, bodyErr := req.GetBody()
			if bodyErr != nil {
				return nil, fmt.Errorf("failed to reset request body for retry: %w", bodyErr)
			}
			req.Body = body
		}

		resp, err = t.base.RoundTrip(req)
		if err != nil {
			return nil, err
		}

		if !shouldRetryStatus(resp.StatusCode) || attempt == t.maxRetries || !canReplayRequest(req) {
			return resp, nil
		}

		delay := t.retryDelay(resp, attempt)
		_ = resp.Body.Close()

		// Push the host's next allowed slot forward so concurrent processes also back off.
		t.pushHostBackoff(host, delay)

		if err := sleepContext(req.Context(), delay); err != nil {
			return nil, err
		}
	}

	return resp, err
}

func (t *RateLimitedTransport) intervalForHost(host string) time.Duration {
	if t.defaultInterval == 0 {
		return 0
	}
	for suffix, d := range hostIntervals {
		if host == suffix || strings.HasSuffix(host, "."+suffix) {
			if d > t.defaultInterval {
				return d
			}
			return t.defaultInterval
		}
	}
	return t.defaultInterval
}

func (t *RateLimitedTransport) waitSlot(ctx context.Context, host string, interval time.Duration) error {
	if interval <= 0 || host == "" {
		return nil
	}

	jittered := t.applyJitter(interval)
	slot, err := t.reserveSlot(host, jittered)
	if err != nil {
		// Fallback to in-memory reservation if file lock fails.
		slot = t.reserveSlotInMemory(host, jittered)
	}

	wait := time.Until(slot)
	if wait <= 0 {
		return nil
	}
	return sleepContext(ctx, wait)
}

func (t *RateLimitedTransport) reserveSlot(host string, step time.Duration) (time.Time, error) {
	if t.lockDir == "" {
		return t.reserveSlotInMemory(host, step), nil
	}

	lockPath := filepath.Join(t.lockDir, sanitizeHost(host)+".lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return time.Time{}, err
	}
	defer f.Close()

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return time.Time{}, err
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()

	now := time.Now()
	slot := now

	buf := make([]byte, 32)
	if n, readErr := f.ReadAt(buf, 0); readErr == nil || n > 0 {
		if ns, parseErr := strconv.ParseInt(strings.TrimSpace(string(buf[:n])), 10, 64); parseErr == nil {
			if candidate := time.Unix(0, ns); candidate.After(now) {
				slot = candidate
			}
		}
	}

	next := slot.Add(step)
	if err := f.Truncate(0); err == nil {
		_, _ = f.WriteAt([]byte(strconv.FormatInt(next.UnixNano(), 10)), 0)
	}

	return slot, nil
}

func (t *RateLimitedTransport) reserveSlotInMemory(host string, step time.Duration) time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()

	now := time.Now()
	slot := now
	if next, ok := t.inMemNext[host]; ok && next.After(now) {
		slot = next
	}
	t.inMemNext[host] = slot.Add(step)
	return slot
}

func (t *RateLimitedTransport) pushHostBackoff(host string, delay time.Duration) {
	if host == "" || delay <= 0 {
		return
	}
	target := time.Now().Add(delay)

	t.mu.Lock()
	if cur, ok := t.inMemNext[host]; !ok || target.After(cur) {
		t.inMemNext[host] = target
	}
	t.mu.Unlock()

	if t.lockDir == "" {
		return
	}
	lockPath := filepath.Join(t.lockDir, sanitizeHost(host)+".lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return
	}
	defer f.Close()

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()

	cur := time.Time{}
	buf := make([]byte, 32)
	if n, readErr := f.ReadAt(buf, 0); readErr == nil || n > 0 {
		if ns, parseErr := strconv.ParseInt(strings.TrimSpace(string(buf[:n])), 10, 64); parseErr == nil {
			cur = time.Unix(0, ns)
		}
	}
	if target.After(cur) {
		if err := f.Truncate(0); err == nil {
			_, _ = f.WriteAt([]byte(strconv.FormatInt(target.UnixNano(), 10)), 0)
		}
	}
}

func (t *RateLimitedTransport) applyJitter(d time.Duration) time.Duration {
	if t.jitterFraction <= 0 {
		return d
	}
	factor := 1.0 + (rand.Float64()*2-1)*t.jitterFraction
	if factor < 0.1 {
		factor = 0.1
	}
	return time.Duration(float64(d) * factor)
}

func (t *RateLimitedTransport) retryDelay(resp *http.Response, attempt int) time.Duration {
	if ra := strings.TrimSpace(resp.Header.Get("Retry-After")); ra != "" {
		if secs, err := strconv.Atoi(ra); err == nil && secs > 0 {
			return time.Duration(secs) * time.Second
		}
	}
	backoff := t.baseBackoff << attempt
	return t.applyJitter(backoff)
}

func shouldRetryStatus(code int) bool {
	return code == http.StatusTooManyRequests || code == http.StatusServiceUnavailable
}

func canReplayRequest(req *http.Request) bool {
	if req.Method == http.MethodGet || req.Method == http.MethodHead {
		return true
	}
	return req.Body == nil || req.GetBody != nil
}

func sanitizeHost(host string) string {
	return strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '-' {
			return r
		}
		return '_'
	}, host)
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
