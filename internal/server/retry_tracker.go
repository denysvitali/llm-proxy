package server

// Retry metric phases and outcomes.
const (
	retryPhaseConnect = "connect"
	retryPhaseBody    = "body"

	retryRecovered = "recovered"
	retryExhausted = "exhausted"
	retrySurfaced  = "surfaced"
)

// upstreamPhase names the stage of an upstream exchange a retry belongs to;
// String yields the byte-identical metric label.
type upstreamPhase int

const (
	// upstreamPhaseConnect: Send failed or returned a transient status.
	upstreamPhaseConnect upstreamPhase = iota
	// upstreamPhaseBody: a 2xx response body broke or ended empty.
	upstreamPhaseBody
)

func (p upstreamPhase) String() string {
	switch p {
	case upstreamPhaseConnect:
		return retryPhaseConnect
	case upstreamPhaseBody:
		return retryPhaseBody
	default:
		return "unknown"
	}
}

// retryState classifies how one phase's attempts end. The terminal states
// recovered, exhausted, and surfaced render as their metric labels.
//
//	active --retried-->           active     (retry attempt metric)
//	active --succeeded-->         unneeded   (no retries: no metric)
//	active --succeeded-->         recovered  (after retries)
//	active --exhausted-->         exhausted
//	active --surfaced-->          surfaced   (body phase, output flowed)
//	active --rejected-->          rejected   (invalid request: no metric)
//	active --abandoned-->         abandoned  (client gone or unwritable: no metric)
//	active --concluded(failed)--> unneeded | exhausted | recovered
//
// Every state but active is terminal; transitions out of one are ignored.
type retryState int

const (
	retryStateActive retryState = iota
	retryStateUnneeded
	retryStateRecovered
	retryStateExhausted
	retryStateSurfaced
	retryStateRejected
	retryStateAbandoned
)

func (st retryState) String() string {
	switch st {
	case retryStateActive:
		return "active"
	case retryStateUnneeded:
		return "unneeded"
	case retryStateRecovered:
		return retryRecovered
	case retryStateExhausted:
		return retryExhausted
	case retryStateSurfaced:
		return retrySurfaced
	case retryStateRejected:
		return "rejected"
	case retryStateAbandoned:
		return "abandoned"
	default:
		return "unknown"
	}
}

// retryTracker owns the retry state of one phase and records its metrics.
type retryTracker struct {
	metrics        *Metrics
	phase          upstreamPhase
	backend, model string
	state          retryState
	retries        int
}

func (s *Server) newRetryTracker(phase upstreamPhase, rt route) *retryTracker {
	return &retryTracker{metrics: s.metrics, phase: phase, backend: rt.backend.Name(), model: rt.model}
}

// retried counts one more upstream attempt; the phase stays active.
func (t *retryTracker) retried() {
	if t.state != retryStateActive {
		return
	}
	t.retries++
	t.metrics.noteRetryAttempt(t.phase.String(), t.backend, t.model)
}

func (t *retryTracker) succeeded() { t.concluded(false) }

// concluded ends a phase whose last attempt is final either way:
// nothing is recorded unless a retry happened.
func (t *retryTracker) concluded(failed bool) {
	switch {
	case t.state != retryStateActive:
	case t.retries == 0:
		t.state = retryStateUnneeded
	case failed:
		t.end(retryStateExhausted)
	default:
		t.end(retryStateRecovered)
	}
}

func (t *retryTracker) exhausted() { t.end(retryStateExhausted) }
func (t *retryTracker) surfaced()  { t.end(retryStateSurfaced) }
func (t *retryTracker) rejected()  { t.end(retryStateRejected) }
func (t *retryTracker) abandoned() { t.end(retryStateAbandoned) }

// end moves an active phase into a terminal state, recording the outcome
// metric for the states that have one.
func (t *retryTracker) end(next retryState) {
	if t.state != retryStateActive {
		return
	}
	t.state = next
	switch next {
	case retryStateRecovered, retryStateExhausted, retryStateSurfaced:
		t.metrics.noteRetryOutcome(t.phase.String(), next.String(), t.backend, t.model)
	}
}
