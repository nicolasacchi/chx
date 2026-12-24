package client

import (
	"io"
	"math/rand"
	"net/http"
	"strconv"
	"time"

	"github.com/nicolasacchi/clicore/httpclient"
)

const (
	// DefaultTimeout: chx default 60s to absorb ClickHouse Cloud cold-boot
	// (services suspend after ~15min idle, first query may take 10–30s to wake).
	DefaultTimeout = 60 * time.Second
	MaxRetries     = 3
)

// retryableErr wraps an APIError that may succeed on retry, with an optional
// server-suggested Retry-After delay.
type retryableErr struct {
	apiErr     *APIError
	retryAfter time.Duration
}

func (r retryableErr) Error() string { return r.apiErr.Error() }

// BackoffDelay computes exponential backoff (1s/2s/4s) + jitter for retry attempt n
// (1-indexed). Honors retryableErr.retryAfter when set (e.g., from a Retry-After header).
func BackoffDelay(lastErr error, attempt int) time.Duration {
	if r, ok := lastErr.(retryableErr); ok && r.retryAfter > 0 {
		return r.retryAfter
	}
	base := time.Duration(1<<(attempt-1)) * time.Second
	jitter := time.Duration(rand.Int63n(int64(500 * time.Millisecond)))
	return base + jitter
}

// ShouldRetryStatus returns true for 429 and 5xx — the canonical retry set.
func ShouldRetryStatus(code int) bool {
	return code == 429 || (code >= 500 && code < 600)
}

// shouldRetrySQLStatus is the write-aware variant used by the SQL path. A 429 is
// rejected before execution, so it's always retryable. A 5xx after a --write is
// ambiguous (the DDL/DML may have committed), so it is surfaced rather than
// re-sent; reads keep the canonical 5xx retry.
func shouldRetrySQLStatus(code int, write bool) bool {
	if code == 429 {
		return true
	}
	if write {
		return false
	}
	return ShouldRetryStatus(code)
}

// shouldRetryCloudStatus is the same rule for the Cloud API. After a 5xx on a
// POST or PATCH the change may have been applied (POST /services creates a billed
// service), so it is surfaced rather than re-sent.
func shouldRetryCloudStatus(method string, code int) bool {
	if method == http.MethodPost || method == http.MethodPatch {
		return code == http.StatusTooManyRequests
	}
	return ShouldRetryStatus(code)
}

// retryMethodFor maps a SQL request's write-ness to the HTTP method clicore's
// retry policy should reason about. Reads are POST-on-the-wire but idempotent,
// so they advertise GET (retry transient network errors); writes advertise their
// real POST so a non-idempotent mutation is never blindly re-sent.
func retryMethodFor(write bool) string {
	if write {
		return http.MethodPost
	}
	return http.MethodGet
}

// ShouldRetryNetwork delegates to clicore's canonical policy: retry only an
// idempotent method on a transient (non-permanent) network error — never a
// permanent error (TLS/x509, DNS NXDOMAIN, ctx cancel; fixes SEC-6) and never a
// non-idempotent write. ClickHouse reads are POST-transported but idempotent,
// so the SQL path passes http.MethodGet; the Cloud path passes its real method.
func ShouldRetryNetwork(method string, err error) bool {
	return httpclient.ShouldRetryNetwork(method, err)
}

// ParseRetryAfter reads a Retry-After response header value as a delta-seconds int.
// HTTP-date form (RFC 7231 §7.1.3) is not handled in v0.
func ParseRetryAfter(s string) time.Duration {
	if s == "" {
		return 0
	}
	if secs, err := strconv.Atoi(s); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	return 0
}

// AsRetryable wraps an APIError + Retry-After hint into a retryableErr.
// Both clients (sql.go, cloud.go) use this when looping over BackoffDelay.
func AsRetryable(e *APIError, h http.Header) error {
	return retryableErr{apiErr: e, retryAfter: ParseRetryAfter(h.Get("Retry-After"))}
}

// --- verbose plumbing (matches stx pattern) ---

// VerboseStderr is a var so tests can swap it.
var VerboseStderr = func() io.Writer { return verboseDest }

var verboseDest io.Writer = io.Discard

// SetVerboseDest lets the command layer route verbose output (default: io.Discard).
func SetVerboseDest(w io.Writer) { verboseDest = w }

// --- small helpers ---

// IntStr returns strconv.Itoa(n) — used by callers building URL params.
func IntStr(n int) string { return strconv.Itoa(n) }
