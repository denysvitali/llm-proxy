package server

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/denysvitali/llm-proxy/internal/backend"
)

const (
	// midstreamRetries is how many extra attempts a broken upstream response
	// body gets while nothing has been forwarded to the client yet. The
	// client only experiences a longer wait.
	midstreamRetries = 2
	// retryBaseDelay spaces the first retry from the failed attempt; later
	// retries double each time, up to the max backoff cap.
	retryBaseDelay = 750 * time.Millisecond
	// defaultRetryAttempts caps retries for statuses the client must never
	// see. They remain bounded so a permanently unhealthy upstream cannot
	// keep a request alive forever. Per-backend override:
	// backends[].retry_attempts.
	defaultRetryAttempts = 3
	// defaultRetryMaxBackoff caps provider-supplied Retry-After delays and
	// the exponential backoff so a bad or extreme header cannot stall
	// requests indefinitely. Per-backend override: backends[].retry_max_backoff.
	defaultRetryMaxBackoff = 30 * time.Second
)

// retryBudget is the retry policy for one backend, resolved from config with
// defaults filled in.
type retryBudget struct {
	attempts   int           // extra connection-phase attempts after a transient failure
	maxBackoff time.Duration // cap on any single retry pause
}

func (s *Server) retryBudgetFor(backendName string) retryBudget {
	b := retryBudget{attempts: defaultRetryAttempts, maxBackoff: defaultRetryMaxBackoff}
	if bc, ok := s.cfg.BackendByType(backendName); ok {
		if bc.RetryAttempts != nil {
			b.attempts = *bc.RetryAttempts
		}
		if bc.RetryMaxBackoff > 0 {
			b.maxBackoff = bc.RetryMaxBackoff
		}
	}
	return b
}

// delay takes the longer of the exponential pause and a provider's relative
// Retry-After, saturating both before duration arithmetic can overflow.
func (b retryBudget) delay(attempt int, header http.Header) time.Duration {
	delay := min(retryBaseDelay, b.maxBackoff)
	for i := 0; i < attempt && delay < b.maxBackoff; i++ {
		delay += min(delay, b.maxBackoff-delay)
	}
	value := strings.TrimSpace(header.Get("Retry-After"))
	if value == "" {
		return delay
	}
	seconds, err := strconv.ParseInt(value, 10, 64)
	if err != nil || seconds <= 0 {
		return delay
	}
	if seconds > int64(b.maxBackoff/time.Second) {
		return b.maxBackoff
	}
	return max(delay, time.Duration(seconds)*time.Second)
}

func (b retryBudget) pause(ctx context.Context, attempt int, header http.Header) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(b.delay(attempt, header)):
		return ctx.Err() == nil
	}
}

// retryableUpstream reports whether a connection-phase outcome deserves
// another attempt: transport errors always, and transient server-side
// statuses (500/502/503/504) — the class providers use for a temporary
// internal fault while nothing has been forwarded to the client. A provider
// that means a 5xx as a definitive verdict must say so with backend.Terminal
// (or an error) instead.
//
// Every 4xx is relayed on the first attempt: a rate limit or an invalid
// request is the upstream's answer for this request, not a transient fault,
// so retrying it only stalls the client. 501 is left out as well: "not
// implemented" is a permanent property of the endpoint, not an outage.
func retryableUpstream(resp *backend.Response, err error) bool {
	if err != nil {
		// Most backend errors are transport faults worth another attempt, but a
		// Terminal one is a definitive verdict: retrying cannot change the
		// answer, and when the provider counts requests against a risk budget
		// each repeat makes the client wait out the whole backoff to reach it.
		return !backend.IsTerminal(err)
	}
	switch resp.Status {
	case http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}
