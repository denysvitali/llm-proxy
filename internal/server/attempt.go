package server

import (
	"crypto/rand"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/denysvitali/llm-proxy/internal/shape"
	"github.com/denysvitali/llm-proxy/internal/stats"
)

// attemptPhase is the lifecycle of one tracked upstream attempt.
//
//	state             event             next state
//	attemptPending    noteFirstByte     attemptFirstByte (TTFT stamped once)
//	attemptPending    done              attemptDone      (recorded once)
//	attemptFirstByte  noteFirstByte     attemptFirstByte (no-op)
//	attemptFirstByte  done              attemptDone      (recorded once)
//	attemptDone       done              attemptDone      (no-op)
//	attemptDone       noteFirstByte     attemptDone      (stamp has no effect)
//
// The first-byte edge is an atomic CAS on firstAt so concurrent body readers
// stay lock-free; the done edge runs on the owning goroutine.
type attemptPhase uint8

const (
	attemptPending attemptPhase = iota
	attemptFirstByte
	attemptDone
)

func (p attemptPhase) String() string {
	switch p {
	case attemptPending:
		return "pending"
	case attemptFirstByte:
		return "first-byte"
	case attemptDone:
		return "done"
	}
	return "attemptPhase(" + strconv.Itoa(int(p)) + ")"
}

// tracker accumulates one upstream request's observations until done(),
// which hands the frozen result to the stats store.
type tracker struct {
	store    *stats.Store
	labels   []string // backend, model
	start    time.Time
	firstAt  atomic.Int64 // unix nanos of first upstream byte, 0 = none yet
	status   string
	errMsg   string // bounded summary of the upstream failure when status != 2xx
	bodyFail bool   // a 2xx reply turned out to carry an error object
	rep      stats.Usage
	finished bool // attemptDone latch; see phase
	request  stats.InspectedRequest
	shapes   stats.ShapeTrace
	// native marks a passthrough exchange, where the relayed bytes are the
	// upstream body itself; the response shape then needs no second tap.
	native   bool
	response *sniffer
}

// track starts recording a dispatched upstream request.
func (s *Server) track(backendName, model string) *tracker {
	return newTracker(s.stats, backendName, model)
}

func newTracker(store *stats.Store, backendName, model string) *tracker {
	return &tracker{
		store:  store,
		labels: []string{backendName, model},
		start:  time.Now(),
		status: stats.StatusError,
	}
}

// inspect gives the attempt an inspection record, so it appears in the
// dashboard's request feed.
func (t *tracker) inspect(proxyID, kind string) {
	t.request = stats.InspectedRequest{
		ID: rand.Text(), ProxyRequestID: proxyID,
		Backend: t.labels[0], Model: t.labels[1], Kind: kind,
	}
}

// phase derives the attempt's lifecycle state from the done latch and the
// atomic first-byte stamp.
func (t *tracker) phase() attemptPhase {
	if t.finished {
		return attemptDone
	}
	if t.firstAt.Load() != 0 {
		return attemptFirstByte
	}
	return attemptPending
}

// succeeded reports the attempt outcome: an upstream 2xx whose body was not
// an error object. stats.StatusError (no upstream response) never succeeds.
func (t *tracker) succeeded() bool {
	return !t.bodyFail && strings.HasPrefix(t.status, "2")
}

// markBodyFailure flags an HTTP-success reply whose body is an error object
// (fronting gateways and quota-limited providers answer that way). The
// exchange still failed — the client gets an error — so stats must not count
// it as a success.
func (t *tracker) markBodyFailure() {
	t.bodyFail = true
}

// noteUpstreamError records why a non-2xx upstream reply (or transport
// failure) happened. The message is trimmed to an upstream error summary so
// the dashboard can show the provider's own words.
func (t *tracker) noteUpstreamError(body []byte) {
	t.errMsg = stats.TruncateMessage(upstreamErrorSummary(body))
}

// noteTransportError records a failure that never produced an upstream HTTP
// response (dial error, timeout, context cancellation mid-dispatch).
func (t *tracker) noteTransportError(err error) {
	if err == nil {
		return
	}
	t.errMsg = stats.TruncateMessage(fmt.Sprintf("%v", err))
}

// noteFirstByte is the pending → first-byte transition: it stamps the TTFT
// moment and is effective only for the first byte (lock-free CAS).
func (t *tracker) noteFirstByte() {
	t.firstAt.CompareAndSwap(0, time.Now().UnixNano())
}

// setUpstreamStatus records the upstream HTTP status as the outcome.
func (t *tracker) setUpstreamStatus(status int) {
	if status != 0 {
		t.status = strconv.Itoa(status)
	}
}

// done freezes the observations once, so every storage adapter sees the same
// completion timestamp, outcome, usage, and latency values.
func (t *tracker) done() {
	if t.phase() == attemptDone {
		return
	}
	t.finished = true
	t.finishResponse()
	t.finishShapes()
	a := stats.Attempt{
		At: time.Now(), Backend: t.labels[0], Model: t.labels[1],
		Status: t.status, Success: t.succeeded(),
		Message: t.errMsg, Usage: t.rep, Request: t.request,
	}
	// Latency describes generation: an error body (a 429 answered in a
	// millisecond) has a first byte too, but recording it would drag TTFT and
	// e2e toward zero for exactly the backends that are failing.
	if first := t.firstAt.Load(); first != 0 && a.Success {
		a.TTFT = time.Unix(0, first).Sub(t.start).Seconds()
		a.E2E = a.At.Sub(t.start).Seconds()
		// Exclude prompt processing and queueing from the generation window.
		if window := a.At.Sub(time.Unix(0, first)).Seconds(); t.rep.Output > 0 && window > 0.05 {
			a.Throughput = float64(t.rep.Output) / window
		}
	}
	t.store.RecordAttempt(a)
}

func (tr *tracker) inspectExchange(id string, plan preparedRoute) {
	req, wire, env := plan.req, plan.wire, plan.env
	// Keep only request metadata in the dashboard history. The request and
	// translated payloads can contain prompts, tool inputs, and credentials;
	// neither should outlive this exchange in proxy-owned state.
	tr.inspect(id, string(req.Kind))
	// Record the key/type structure of both request sides: what the client
	// sent and what this attempt actually forwards. Values never leave here.
	tr.shapes.ClientKind, tr.shapes.WireKind = string(env.kind), string(req.Kind)
	tr.native = wire.native
	tr.noteClientRequest(env.clientShape)
	// Model and output-limit rewrites only replace scalar values of the
	// same type. MCP flattening and reasoning injection can change keys.
	if wire.native && !env.flattened && env.reasoningEffort == "" {
		tr.noteUpstreamRequest(env.clientShape)
	} else {
		tr.noteUpstreamRequest(shape.Infer(req.RawBody))
	}
}
