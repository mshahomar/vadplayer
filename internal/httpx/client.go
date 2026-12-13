// Package httpx is a small HTTP client for calling public APIs politely.
//
// It applies a token-bucket limit per host, retries throttled (429), failed
// upstream (502/503/504) and transient network errors with capped
// exponential backoff and full jitter, and honours Retry-After. A 429 on one
// request pauses every request to that host, not just the one that got it.
package httpx

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// Limit is a token-bucket rate: RPS requests per second, with bursts of Burst.
type Limit struct {
	RPS   float64
	Burst int
}

// Config tunes a Client. Zero values take the defaults noted on each field.
type Config struct {
	UserAgent    string           // sent on every request
	Default      Limit            // hosts not in PerHost; default 2 rps, burst 2
	PerHost      map[string]Limit // keyed by hostname, e.g. "archive.org"
	MaxRetries   int              // retries after the first attempt; default 4
	BaseBackoff  time.Duration    // default 500ms
	MaxBackoff   time.Duration    // also the longest Retry-After obeyed; default 30s
	Timeout      time.Duration    // per attempt; default 20s
	MaxBodyBytes int64            // default 8 MiB
	Transport    http.RoundTripper
}

// Client is safe for concurrent use. Share one across providers so limits are
// enforced per host for the whole process.
type Client struct {
	cfg   Config
	hc    *http.Client
	mu    sync.Mutex
	hosts map[string]*hostState
	sleep func(context.Context, time.Duration) error // swapped in tests
}

type hostState struct {
	lim          *rate.Limiter
	mu           sync.Mutex
	blockedUntil time.Time
}

// StatusError is a non-2xx response that was not (or no longer) retried.
type StatusError struct {
	URL     string
	Code    int
	Snippet string
}

func (e *StatusError) Error() string {
	s := fmt.Sprintf("GET %s: HTTP %d", e.URL, e.Code)
	if e.Snippet != "" {
		s += ": " + e.Snippet
	}
	return s
}

// RateLimited reports whether the upstream was still throttling us.
func (e *StatusError) RateLimited() bool { return e.Code == http.StatusTooManyRequests }

// New returns a Client with cfg's zero fields filled with defaults.
func New(cfg Config) *Client {
	if cfg.Default.RPS <= 0 {
		cfg.Default = Limit{RPS: 2, Burst: 2}
	}
	if cfg.MaxRetries <= 0 {
		cfg.MaxRetries = 4
	}
	if cfg.BaseBackoff <= 0 {
		cfg.BaseBackoff = 500 * time.Millisecond
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = 30 * time.Second
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 20 * time.Second
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = 8 << 20
	}
	if cfg.UserAgent == "" {
		cfg.UserAgent = "vadplayer/0.2 (terminal video player)"
	}
	tr := cfg.Transport
	if tr == nil {
		tr = http.DefaultTransport
	}
	return &Client{
		cfg:   cfg,
		hc:    &http.Client{Transport: tr},
		hosts: map[string]*hostState{},
		sleep: sleepCtx,
	}
}

// GetJSON fetches rawURL and decodes its JSON body into v. A body that is not
// JSON (an HTML block or challenge page, say) is an error, never empty data.
func (c *Client) GetJSON(ctx context.Context, rawURL string, v any) error {
	body, err := c.Get(ctx, rawURL)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Errorf("GET %s: response is not the expected JSON (%v): %s", rawURL, err, snippet(body))
	}
	return nil
}

// Get fetches rawURL, applying the host's rate limit and the retry policy.
func (c *Client) Get(ctx context.Context, rawURL string) ([]byte, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	hs := c.host(u.Hostname())

	var lastErr error
	for attempt := 0; ; attempt++ {
		if err := hs.wait(ctx, c.sleep); err != nil {
			return nil, err
		}
		body, resp, err := c.once(ctx, rawURL)

		var delay time.Duration
		switch {
		case err != nil:
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if !retryable(err) {
				return nil, err
			}
			lastErr, delay = err, c.backoff(attempt)

		case resp.StatusCode >= 200 && resp.StatusCode < 300:
			return body, nil

		case retryableStatus(resp.StatusCode):
			lastErr = &StatusError{URL: rawURL, Code: resp.StatusCode, Snippet: snippet(body)}
			delay = c.backoff(attempt)
			if ra, ok := retryAfter(resp.Header, time.Now()); ok {
				if ra > c.cfg.MaxBackoff {
					// Told to come back later than we are willing to wait.
					return nil, lastErr
				}
				delay = ra
			}
			if resp.StatusCode == http.StatusTooManyRequests {
				hs.block(delay)
			}

		default:
			return nil, &StatusError{URL: rawURL, Code: resp.StatusCode, Snippet: snippet(body)}
		}

		if attempt >= c.cfg.MaxRetries {
			return nil, fmt.Errorf("gave up after %d attempts: %w", attempt+1, lastErr)
		}
		if err := c.sleep(ctx, delay); err != nil {
			return nil, err
		}
	}
}

func (c *Client) once(ctx context.Context, rawURL string) ([]byte, *http.Response, error) {
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", c.cfg.UserAgent)
	req.Header.Set("Accept", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, c.cfg.MaxBodyBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if int64(len(body)) > c.cfg.MaxBodyBytes {
		return nil, nil, fmt.Errorf("GET %s: response larger than %d bytes", rawURL, c.cfg.MaxBodyBytes)
	}
	return body, resp, nil
}

func (c *Client) host(name string) *hostState {
	c.mu.Lock()
	defer c.mu.Unlock()
	hs, ok := c.hosts[name]
	if !ok {
		l, found := c.cfg.PerHost[name]
		if !found {
			l = c.cfg.Default
		}
		if l.Burst < 1 {
			l.Burst = 1
		}
		hs = &hostState{lim: rate.NewLimiter(rate.Limit(l.RPS), l.Burst)}
		c.hosts[name] = hs
	}
	return hs
}

// backoff is capped exponential backoff with full jitter.
func (c *Client) backoff(attempt int) time.Duration {
	d := c.cfg.BaseBackoff << uint(attempt)
	if d <= 0 || d > c.cfg.MaxBackoff {
		d = c.cfg.MaxBackoff
	}
	return time.Duration(rand.Int63n(int64(d)) + 1)
}

func (h *hostState) wait(ctx context.Context, sleep func(context.Context, time.Duration) error) error {
	h.mu.Lock()
	until := h.blockedUntil
	h.mu.Unlock()
	if d := time.Until(until); d > 0 {
		if err := sleep(ctx, d); err != nil {
			return err
		}
	}
	return h.lim.Wait(ctx)
}

func (h *hostState) block(d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if t := time.Now().Add(d); t.After(h.blockedUntil) {
		h.blockedUntil = t
	}
}

func retryableStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// retryable reports whether a transport error may succeed on a later try.
// A missing DNS record, a bad certificate or a malformed URL will not.
func retryable(err error) bool {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return dnsErr.IsTimeout || dnsErr.IsTemporary
	}
	var certErr *x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	var invalid x509.CertificateInvalidError
	if errors.As(err, &certErr) || errors.As(err, &hostErr) || errors.As(err, &invalid) {
		return false
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) && strings.Contains(urlErr.Err.Error(), "unsupported protocol") {
		return false
	}
	return true
}

// retryAfter parses Retry-After as delta-seconds or an HTTP date.
func retryAfter(h http.Header, now time.Time) (time.Duration, bool) {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(v); err == nil && secs >= 0 {
		return time.Duration(secs) * time.Second, true
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := t.Sub(now); d > 0 {
			return d, true
		}
		return 0, true
	}
	return 0, false
}

func snippet(b []byte) string {
	s := strings.Join(strings.Fields(string(b)), " ")
	if len(s) > 160 {
		s = s[:160] + "…"
	}
	return s
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
