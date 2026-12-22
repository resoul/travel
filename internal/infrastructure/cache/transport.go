package cache

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
)

type httpCachePayload struct {
	StatusCode int                 `json:"status_code"`
	Header     map[string][]string `json:"header"`
	Body       []byte              `json:"body"`
}

// CachedTransport wraps an http.RoundTripper with disk-based caching for GET requests.
type CachedTransport struct {
	base http.RoundTripper
	c    Cache
	ttl  time.Duration
}

// NewCachedTransport creates an http.RoundTripper that caches GET responses.
func NewCachedTransport(base http.RoundTripper, c Cache, ttl time.Duration) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	if ttl <= 0 {
		ttl = 1 * time.Hour
	}
	return &CachedTransport{
		base: base,
		c:    c,
		ttl:  ttl,
	}
}

// RoundTrip executes the HTTP request or returns cached response if available.
func (t *CachedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	cacheKey, ok := buildCacheKey(req)
	if !ok {
		return t.base.RoundTrip(req)
	}

	if cachedData, found, err := t.c.Get(cacheKey); err == nil && found {
		var payload httpCachePayload
		if err := json.Unmarshal(cachedData, &payload); err == nil {
			header := http.Header{}
			for k, vv := range payload.Header {
				for _, v := range vv {
					header.Add(k, v)
				}
			}
			header.Set("X-Cache", "HIT")

			resp := &http.Response{
				StatusCode: payload.StatusCode,
				Status:     http.StatusText(payload.StatusCode),
				Proto:      "HTTP/1.1",
				ProtoMajor: 1,
				ProtoMinor: 1,
				Header:     header,
				Body:       io.NopCloser(bytes.NewReader(payload.Body)),
				Request:    req,
			}
			return resp, nil
		}
	}

	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}

	// Only cache 200 OK responses
	if resp.StatusCode == http.StatusOK && resp.Body != nil {
		bodyBytes, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}

		payload := httpCachePayload{
			StatusCode: resp.StatusCode,
			Header:     resp.Header,
			Body:       bodyBytes,
		}

		if payloadBytes, err := json.Marshal(payload); err == nil {
			_ = t.c.Set(cacheKey, payloadBytes, t.ttl)
		}

		resp.Header.Set("X-Cache", "MISS")
		resp.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	}

	return resp, nil
}

func buildCacheKey(req *http.Request) (string, bool) {
	switch req.Method {
	case http.MethodGet, http.MethodHead:
		return "http:" + req.URL.String(), true
	case http.MethodPost:
		if isAuthURL(req.URL.String()) {
			return "", false
		}
		var bodyBytes []byte
		if req.Body != nil {
			var err error
			bodyBytes, err = io.ReadAll(req.Body)
			_ = req.Body.Close()
			if err != nil {
				return "", false
			}
			req.Body = io.NopCloser(bytes.NewReader(bodyBytes))
			req.GetBody = func() (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(bodyBytes)), nil
			}
		}
		sum := sha256.Sum256(bodyBytes)
		return "http:POST:" + req.URL.String() + ":" + hex.EncodeToString(sum[:]), true
	default:
		return "", false
	}
}

func isAuthURL(rawURL string) bool {
	low := strings.ToLower(rawURL)
	return strings.Contains(low, "login") || strings.Contains(low, "auth") || strings.Contains(low, "token")
}
