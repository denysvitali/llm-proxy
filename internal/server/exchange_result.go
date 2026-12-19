package server

import (
	"net/http"

	"github.com/denysvitali/llm-proxy/internal/translate"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// exchangeOutcome describes delivery to the client independently of whether
// the fallback chain can try another backend.
type exchangeOutcome int

const (
	// exchangeOK: the backend served the request to completion.
	exchangeOK exchangeOutcome = iota
	// exchangeFailed: the backend failed, or delivery to the client failed.
	exchangeFailed
	// exchangeSurfaced: content had already flowed when the upstream broke;
	// the failure was surfaced as the client protocol's in-band error and
	// replaying on another backend would duplicate output.
	exchangeSurfaced
	// exchangeRejected: a non-retryable upstream rejection was relayed to the
	// client verbatim (typically a 4xx the fallback would repeat).
	exchangeRejected
	// exchangeCanceled: the client stopped waiting before completion.
	exchangeCanceled
)

// String renders an outcome for span attributes.
func (o exchangeOutcome) String() string {
	switch o {
	case exchangeOK:
		return "ok"
	case exchangeFailed:
		return "failed"
	case exchangeSurfaced:
		return "surfaced"
	case exchangeRejected:
		return "rejected"
	case exchangeCanceled:
		return "canceled"
	default:
		return "unknown"
	}
}

// exchangeResult keeps the delivery verdict, response commitment, and replay
// policy separate. A final 502 is a committed failure, not a successful
// exchange; an uncommitted failure may be handed to another backend. The
// commitment/replay pair is read through stage() and changed only by the
// transitions below.
type exchangeResult struct {
	outcome          exchangeOutcome
	committed        bool
	fallbackEligible bool
	message          string
	rejection        *translate.UpstreamError
}

// exchangeStage is the response-commitment lifecycle of one backend attempt,
// derived from (committed, fallbackEligible):
//
//	handoff   --cancel-->           held       (outcome canceled)
//	handoff   --answerRejection-->  committed  (when a rejection is carried)
//	handoff   --answerFinal-->      committed  (final backend's 502)
//	held      --cancel-->           held
//	held      --answerRejection-->  committed  (relayed 400)
//	committed --cancel-->           committed  (outcome canceled, replay off)
//
// Only handoff lets the fallback chain advance; every other stage ends it.
type exchangeStage int

const (
	// exchangeStageHandoff: nothing reached the client and another backend
	// may replay the request.
	exchangeStageHandoff exchangeStage = iota
	// exchangeStageHeld: nothing reached the client, but replay is not
	// allowed (client gone, or a rejection waiting to be relayed).
	exchangeStageHeld
	// exchangeStageCommitted: a response has been written to the client.
	exchangeStageCommitted
)

func (st exchangeStage) String() string {
	switch st {
	case exchangeStageHandoff:
		return "handoff"
	case exchangeStageHeld:
		return "held"
	case exchangeStageCommitted:
		return "committed"
	default:
		return "unknown"
	}
}

func (r exchangeResult) stage() exchangeStage {
	switch {
	case r.committed:
		return exchangeStageCommitted
	case r.fallbackEligible:
		return exchangeStageHandoff
	default:
		return exchangeStageHeld
	}
}

// canAdvanceChain reports whether the fallback chain may hand the request to
// the next backend.
func (r exchangeResult) canAdvanceChain() bool {
	return r.stage() == exchangeStageHandoff
}

// cancel records that the client stopped waiting. A served exchange keeps its
// verdict; any other outcome becomes canceled and loses replay eligibility.
func (r *exchangeResult) cancel() {
	if r.outcome == exchangeOK {
		return
	}
	r.outcome = exchangeCanceled
	r.fallbackEligible = false
}

// answerRejection relays a carried non-retryable rejection as a 400 while
// nothing has been written yet.
func (r *exchangeResult) answerRejection(w http.ResponseWriter, dialect clientDialect) {
	if r.rejection == nil || r.stage() == exchangeStageCommitted {
		return
	}
	dialect.writeError(w, http.StatusBadRequest, "invalid_request_error", r.rejection.Message)
	r.committed = true
}

// answerFinal writes the last backend's 502 for a failure no fallback can
// take over any more.
func (r *exchangeResult) answerFinal(w http.ResponseWriter, dialect clientDialect) {
	if r.stage() != exchangeStageHandoff {
		return
	}
	dialect.writeError(w, http.StatusBadGateway, "api_error", r.message)
	r.committed = true
	r.fallbackEligible = false
}

// failedExchange is an uncommitted failure another backend may take over.
func failedExchange(message string) exchangeResult {
	return exchangeResult{outcome: exchangeFailed, fallbackEligible: true, message: message}
}

// canceledExchange is an attempt the client abandoned before any response.
func canceledExchange() exchangeResult {
	return exchangeResult{outcome: exchangeCanceled}
}

// servedExchange is a completed exchange; committed reports whether any
// response reached the client.
func servedExchange(committed bool) exchangeResult {
	return exchangeResult{outcome: exchangeOK, committed: committed}
}

// deliveryFailure is a failure that may already have reached the client and
// can never be replayed.
func deliveryFailure(committed bool, message string) exchangeResult {
	return exchangeResult{outcome: exchangeFailed, committed: committed, message: message}
}

// surfacedExchange is a broken stream whose failure was reported in-band.
func surfacedExchange() exchangeResult {
	return exchangeResult{outcome: exchangeSurfaced, committed: true}
}

// relayedRejection is an upstream non-2xx answer already relayed verbatim.
func relayedRejection(message string) exchangeResult {
	return exchangeResult{outcome: exchangeRejected, committed: true, message: message}
}

// finish resolves an uncommitted result once fallback eligibility is known.
func (r exchangeResult) finish(w http.ResponseWriter, dialect clientDialect, final, canceled bool) exchangeResult {
	if canceled {
		r.cancel()
		return r
	}
	r.answerRejection(w, dialect)
	if final {
		r.answerFinal(w, dialect)
	}
	return r
}

func (r exchangeResult) endSpan(span trace.Span) {
	span.SetAttributes(
		attribute.String("llm_proxy.outcome", r.outcome.String()),
		attribute.Bool("llm_proxy.response_committed", r.committed),
		attribute.Bool("llm_proxy.fallback_eligible", r.fallbackEligible),
	)
	// Mark failed attempts so span metrics count per-backend errors even
	// when a fallback later served the request; client cancellation is not
	// a backend failure.
	switch r.outcome {
	case exchangeFailed, exchangeSurfaced, exchangeRejected:
		description := r.message
		if description == "" && r.rejection != nil {
			description = r.rejection.Message
		}
		if description == "" {
			description = r.outcome.String()
		}
		span.SetStatus(codes.Error, description)
	}

	span.End()
}
