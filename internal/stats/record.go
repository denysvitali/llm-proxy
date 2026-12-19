package stats

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// updatedEvent is the payload-less live-update event: dashboards refetch the
// JSON APIs on receipt.
var updatedEvent = []byte(`{"type":"stats-updated"}`)

// requestEvent encodes a completed attempt's inspected request so dashboard
// clients can surface it immediately instead of waiting for the refetch.
// The live payload carries the request summary only: shape trees can be large
// and the dashboard fetches them from /api/shapes/{id} when Inspect is opened.
// It degrades to the payload-less snapshot event if encoding ever fails.
func requestEvent(req InspectedRequest) []byte {
	body, err := json.Marshal(map[string]any{"type": "request", "request": req.withoutShapes()})
	if err != nil {
		return updatedEvent
	}
	return body
}

// Attempt is one finished upstream attempt: the immutable observation shared
// by the process-local metrics, memory/JSON storage, and Redis adapters. It
// never retains a body.
type Attempt struct {
	// At is the completion time; it selects the 5-minute bucket in every
	// adapter.
	At             time.Time
	Backend, Model string
	// Status is the upstream HTTP status as text, or StatusError.
	Status string
	// Success is the attempt outcome: a 2xx whose body was not an error.
	Success bool
	// Message is a bounded failure summary (see TruncateMessage).
	Message string
	Usage   Usage
	// TTFT and E2E are seconds, Throughput output tokens/second; zero
	// values are not observed.
	TTFT, E2E  float64
	Throughput float64
	// Request is the attempt's inspection record. An empty ID keeps it out
	// of the request feed. RecordAttempt stamps its At, Status, and Error.
	Request InspectedRequest
}

func (a Attempt) counters() map[string]int64 {
	counters := map[string]int64{
		"requests": 1, "tokens_in": a.Usage.Input, "tokens_out": a.Usage.Output,
		"cache_read": a.Usage.CacheRead, "cache_write": a.Usage.CacheWrite,
		"tool_calls": a.Usage.ToolCalls,
	}
	if a.Success {
		counters["successes"] = 1
	} else {
		counters["status:"+a.Status] = 1
	}
	return counters
}

func (a Attempt) errorEvent() UpstreamErrorEvent {
	message := a.Message
	if message == "" {
		message = "upstream returned status " + a.Status
	}
	return UpstreamErrorEvent{
		At: a.At, Backend: a.Backend, Model: a.Model, Status: a.Status,
		Message: message, RequestID: a.Request.ID,
	}
}

// RecordAttempt folds one finished upstream attempt into every adapter and
// the activity feeds, then emits a live-update event.
func (st *Store) RecordAttempt(a Attempt) {
	st.recordAttemptMetrics(a)
	st.recordAttemptMemory(a)

	a.Request.At, a.Request.Status, a.Request.Error = a.At, a.Status, a.Message
	st.recordActivityLocal(a)
	if st.storageMode() == storageShared {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_ = st.redis.record(ctx, a, st.cfg.RetentionDays)
		cancel()
	}
	st.notify(requestEvent(a.Request))
}

// Rejection is a request the proxy refused before dispatching it.
type Rejection struct {
	Backend, Model string
	ProxyRequestID string
	// Kind is the wire format that was selected, or empty when none could be.
	Kind    string
	Message string
	// Shapes is kept with the inspection record when it carries content.
	Shapes *ShapeTrace
}

// RecordRejection keeps a request the proxy refused before dispatching it
// (no wire for the client API, or a request the translation cannot encode)
// in the inspection and failure feeds. Nothing reached the backend, so it
// stays out of the backend's request counters and uptime.
func (st *Store) RecordRejection(r Rejection) {
	at := time.Now()
	message := TruncateMessage(r.Message)
	a := Attempt{
		At: at, Backend: r.Backend, Model: r.Model, Status: StatusRejected, Message: message,
		Request: InspectedRequest{
			ID: rand.Text(), At: at, ProxyRequestID: r.ProxyRequestID, Backend: r.Backend, Model: r.Model,
			Kind: r.Kind, Status: StatusRejected, Error: message,
		},
	}
	if r.Shapes.HasContent() {
		a.Request.Shapes = r.Shapes
	}
	st.recordActivityLocal(a)
	if st.storageMode() == storageShared {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_ = st.redis.recordActivity(ctx, a)
		cancel()
	}
	st.notify(requestEvent(a.Request))
}

// recordActivityLocal appends a finished attempt to the process-local
// inspection feed and, when it failed, to the recent-failures feed.
func (st *Store) recordActivityLocal(a Attempt) {
	st.recordRequest(a.Request)
	if a.Success {
		return
	}
	st.recentMu.Lock()
	st.recent = append(st.recent, a.errorEvent())
	if n := len(st.recent); n > maxRecentErrors {
		st.recent = st.recent[n-maxRecentErrors:]
	}
	st.recentMu.Unlock()
}

func (st *Store) recordAttemptMetrics(a Attempt) {
	st.requests.WithLabelValues(a.Backend, a.Model, a.Status).Inc()
	for label, value := range map[string]int64{
		tokenInput: a.Usage.Input, tokenOutput: a.Usage.Output,
		tokenCacheRead: a.Usage.CacheRead, tokenCacheWrit: a.Usage.CacheWrite,
	} {
		st.tokens.WithLabelValues(a.Backend, a.Model, label).Add(float64(value))
	}
	if a.Usage.ToolCalls > 0 {
		st.calls.WithLabelValues(a.Backend, a.Model).Add(float64(a.Usage.ToolCalls))
	}
	if !a.Success {
		st.statuses.WithLabelValues(a.Backend, a.Model, a.Status).Inc()
	}
}

// Observe on the registered metric itself so the dashboard can read its
// process-lifetime distribution without collecting every metric vector.
func observe(hist *prometheus.Histogram, vec *prometheus.HistogramVec, a *Attempt, value float64) {
	if *hist == nil {
		*hist = vec.WithLabelValues(a.Backend, a.Model).(prometheus.Histogram)
	}
	(*hist).Observe(value)
}

func (st *Store) recordAttemptMemory(a Attempt) {
	ms := st.modelFor(a.Backend + "\x00" + a.Model)
	ms.mu.Lock()
	defer ms.mu.Unlock()
	ms.summary = nil
	ms.requests++
	if a.Success {
		ms.successes++
	} else {
		ms.statuses[a.Status]++
	}
	ms.tokensIn += uint64(a.Usage.Input)
	ms.tokensOut += uint64(a.Usage.Output)
	ms.cacheRead += uint64(a.Usage.CacheRead)
	ms.cacheWrite += uint64(a.Usage.CacheWrite)
	ms.toolCalls += uint64(a.Usage.ToolCalls)

	b := ms.bucketForLocked(a.At.Unix() / 300)
	b.Requests++
	if a.Success {
		b.Successes++
	} else {
		b.StatusCodes[a.Status]++
	}
	b.TokensIn += uint64(a.Usage.Input)
	b.TokensOut += uint64(a.Usage.Output)
	b.CacheRead += uint64(a.Usage.CacheRead)
	b.CacheWrite += uint64(a.Usage.CacheWrite)
	b.ToolCalls += uint64(a.Usage.ToolCalls)
	if a.TTFT > 0 {
		observe(&ms.ttft, st.ttft, &a, a.TTFT)
		b.TTFTBuckets[histIndex(ttftEdges, a.TTFT)]++
	}
	if a.E2E > 0 {
		observe(&ms.e2e, st.e2e, &a, a.E2E)
		b.E2EBuckets[histIndex(e2eEdges, a.E2E)]++
	}
	if a.Throughput > 0 {
		observe(&ms.through, st.through, &a, a.Throughput)
		b.ThroughputBuckets[histIndex(tpsEdges, a.Throughput)]++
	}
	st.evictLocked(ms, a.At)
}

// maxErrorMessageLen bounds one upstream error summary kept in stats and the
// recent-errors ring: long enough to hold a provider's sentence, short enough
// that a hostile body cannot bloat memory or the dashboard.
const maxErrorMessageLen = 240

// TruncateMessage folds whitespace and clamps a message to the length kept in
// the failure feeds, marking cut messages with an ellipsis. It is idempotent.
func TruncateMessage(msg string) string {
	msg = strings.Join(strings.Fields(msg), " ")
	runes := []rune(msg)
	if len(runes) <= maxErrorMessageLen {
		return msg
	}
	return string(runes[:maxErrorMessageLen-1]) + "…"
}
