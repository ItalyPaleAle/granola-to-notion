package main

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// rateLimitedClient is a small wrapper around http.Client that:
//   - enforces a minimum interval between requests (a simple client-side throttle), and
//   - retries on 429 / 5xx responses with exponential backoff, honoring Retry-After.
//
// Both the Granola and Notion APIs publish rate limits, so this is shared by both clients.
type rateLimitedClient struct {
	hc          *http.Client
	minInterval time.Duration
	maxRetries  int

	mu   sync.Mutex
	last time.Time
}

func newRateLimitedClient(minInterval time.Duration) *rateLimitedClient {
	return &rateLimitedClient{
		hc:          &http.Client{Timeout: 120 * time.Second},
		minInterval: minInterval,
		maxRetries:  5,
	}
}

// throttle blocks until at least minInterval has elapsed since the previous request.
func (c *rateLimitedClient) throttle() {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if wait := c.minInterval - now.Sub(c.last); wait > 0 {
		time.Sleep(wait)
		now = time.Now()
	}
	c.last = now
}

// do sends a request built fresh on every attempt via buildReq, so that request
// bodies can be safely replayed across retries. It returns the response body bytes
// and status code. Non-2xx statuses are NOT treated as Go errors (so callers can
// inspect them); only transport errors and exhausted retries produce an error.
func (c *rateLimitedClient) do(buildReq func() (*http.Request, error)) ([]byte, int, error) {
	var lastErr error
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		c.throttle()

		req, err := buildReq()
		if err != nil {
			return nil, 0, err
		}

		resp, err := c.hc.Do(req)
		if err != nil {
			lastErr = err
			c.backoff(attempt, 0)
			continue
		}

		body, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			c.backoff(attempt, 0)
			continue
		}

		// Retry on rate-limit and transient server errors.
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			lastErr = fmt.Errorf("http %d: %s", resp.StatusCode, truncate(string(body), 300))
			if attempt < c.maxRetries {
				c.backoff(attempt, retryAfter(resp.Header.Get("Retry-After")))
				continue
			}
		}
		return body, resp.StatusCode, nil
	}
	return nil, 0, fmt.Errorf("request failed after %d attempts: %w", c.maxRetries+1, lastErr)
}

// doJSON is a convenience wrapper for JSON request/response bodies.
func (c *rateLimitedClient) doJSON(method, url string, headers map[string]string, body []byte) ([]byte, int, error) {
	return c.do(func() (*http.Request, error) {
		var r io.Reader
		if body != nil {
			r = bytes.NewReader(body)
		}
		req, err := http.NewRequest(method, url, r)
		if err != nil {
			return nil, err
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		return req, nil
	})
}

func (c *rateLimitedClient) backoff(attempt int, retryAfter time.Duration) {
	if retryAfter > 0 {
		time.Sleep(retryAfter)
		return
	}
	// Exponential backoff: 0.5s, 1s, 2s, 4s, ... capped at 30s.
	d := time.Duration(math.Pow(2, float64(attempt))) * 500 * time.Millisecond
	if d > 30*time.Second {
		d = 30 * time.Second
	}
	time.Sleep(d)
}

// retryAfter parses a Retry-After header value (seconds form only) into a duration.
func retryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		return time.Duration(secs) * time.Second
	}
	return 0
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
