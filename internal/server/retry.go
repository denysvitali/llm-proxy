package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/sirupsen/logrus"

	"github.com/denysvitali/llm-proxy/internal/backend"
	"github.com/denysvitali/llm-proxy/internal/translate"
)

// upstreamFetch performs one upstream attempt for the request.
type upstreamFetch func() (*backend.Response, error)

// sendWithRetry retries transient connection failures before any body is
// delivered. Discarded requests still count in the backend's uptime metrics.
func (s *Server) sendWithRetry(ctx context.Context, log logrus.FieldLogger, rt route, fetch upstreamFetch) (*backend.Response, error) {
	budget := s.retryBudgetFor(rt.backend.Name())
	tracker := s.newRetryTracker(upstreamPhaseConnect, rt)
	for attempt := 0; ; attempt++ {
		resp, err := fetch()
		retryable := retryableUpstream(resp, err)
		if !retryable || attempt >= budget.attempts {
			tracker.concluded(err != nil || retryable)
			return resp, err
		}
		retryLog := log.WithFields(logrus.Fields{
			"attempt":      attempt + 2,
			"max_attempts": budget.attempts + 1,
		})
		var header http.Header
		failed := s.track(rt.backend.Name(), rt.model)
		if resp != nil {
			header = resp.Header
			body := captureErrorBody(resp, failed)
			retryLog = retryLog.WithFields(logrus.Fields{
				"upstream_status": resp.Status,
				"upstream_error":  upstreamErrorSummary(body),
			})
		} else {
			failed.noteTransportError(err)
			retryLog = retryLog.WithError(err)
		}
		failed.done()
		tracker.retried()
		retryLog.Warn("upstream unavailable; retrying")
		if !budget.pause(ctx, attempt, header) {
			tracker.abandoned()
			return nil, ctx.Err()
		}
	}
}

// captureErrorBody reads the bounded error once for metrics, logs and relay.
func captureErrorBody(resp *backend.Response, tr *tracker) []byte {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorRelay))
	_ = resp.Body.Close()
	tr.setUpstreamStatus(resp.Status)
	tr.noteUpstreamError(body)
	return body
}

// relayWithRetry shares a single body retry budget across all four delivery
// paths. Only deliver errors before any output can trigger another fetch.
func (s *Server) relayWithRetry(ctx context.Context, rt route, resp *backend.Response, fetch upstreamFetch, relay *responseRelay) exchangeResult {
	tracker := s.newRetryTracker(upstreamPhaseBody, rt)
	result, err := relay.deliver(resp)
	for err != nil {
		var upstream *translate.UpstreamError
		if relay.env.streaming && errors.As(err, &upstream) && upstream.InvalidRequest() {
			tracker.rejected()
			relay.log.WithError(err).Warn("upstream rejected stream input")
			return exchangeResult{outcome: exchangeRejected, message: upstream.Message, rejection: upstream}
		}
		if tracker.retries >= midstreamRetries || !s.retryBudgetFor(tracker.backend).pause(ctx, tracker.retries, nil) {
			tracker.exhausted()
			relay.log.WithError(err).Warn("upstream body failed before any output")
			if relay.env.streaming {
				return failedExchange(fmt.Sprintf("upstream stream failed: %v", err))
			}
			return failedExchange(fmt.Sprintf("upstream response could not be read: %v", err))
		}
		tracker.retried()
		relay.log.WithError(err).WithField("attempt", tracker.retries).Warn("upstream body failed before any output; retrying")
		resp, err = retryResponse(fetch)
		if err == nil {
			result, err = relay.deliver(resp)
		}
	}
	// A buffered transfer is complete before decoding or writing begins.
	// For streams, client and upstream failures can interrupt the transfer.
	switch {
	case result.outcome == exchangeSurfaced:
		tracker.surfaced()
	case relay.env.streaming && result.outcome == exchangeFailed:
		tracker.abandoned()
	default:
		tracker.succeeded()
	}
	return result
}

// A reconnect during body replay spends the body budget only. A non-2xx
// reply here is a failed replay, never a success body for the translator.
func retryResponse(fetch upstreamFetch) (*backend.Response, error) {
	resp, err := fetch()
	if err != nil {
		return nil, err
	}
	if resp.Status < 200 || resp.Status >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorRelay))
		_ = resp.Body.Close()
		return nil, fmt.Errorf("upstream returned %d %s", resp.Status, http.StatusText(resp.Status))
	}
	return resp, nil
}
