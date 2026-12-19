// Package stats records per-backend, per-model upstream traffic for the
// proxy's dashboard, JSON summaries, and Prometheus metrics. It owns every
// storage adapter (process-local Prometheus, bucketed memory with optional
// JSON persistence, and shared Redis/Valkey) and the recent request and
// failure feeds. It knows nothing about HTTP: callers hand it finished
// observations and read summaries back.
package stats

import (
	"context"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/denysvitali/llm-proxy/internal/config"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/sirupsen/logrus"
)

// Store records per-backend, per-model traffic so the proxy can answer the
// OpenRouter-style questions — is this model up, how fast, how often do its
// tool calls fail — from either Prometheus (/metrics) or the JSON summary
// (/stats) and dashboard. Safe for concurrent use.
type Store struct {
	requests *prometheus.CounterVec   // {backend,model,status}
	ttft     *prometheus.HistogramVec // {backend,model}: send -> first upstream byte
	e2e      *prometheus.HistogramVec // {backend,model}: send -> response fully delivered
	tokens   *prometheus.CounterVec   // {backend,model,type=input|output|cache_read|cache_write}
	through  *prometheus.HistogramVec // {backend,model}: output tokens/sec of the generation window
	calls    *prometheus.CounterVec   // {backend,model}: tool calls observed in upstream responses
	errs     *prometheus.CounterVec   // {backend,model}: errored tool results seen in inbound requests
	statuses *prometheus.CounterVec   // {backend,model,status}: non-2xx upstream replies, status label = code or "error"

	// notify receives every live-update payload (see Options.Notify).
	notify func(event []byte)

	mu      sync.RWMutex // protects models
	models  map[string]*modelStats
	ordered []modelEntry // immutable, invalidated when models change
	cfg     config.StatsConfig

	// recentMu protects the local failure and inspection rings. It retains
	// the latest upstream
	// failures for the dashboard's "recent errors" view; older entries roll
	// off instead of growing without bound.
	recentMu  sync.Mutex
	recent    []UpstreamErrorEvent
	inspected []InspectedRequest

	persistLoop persistLoop

	// redis and redisInitErr are the inputs of storageMode; read the mode
	// rather than testing them directly.
	redis        *redisStats
	redisInitErr error
}

// Options configures New.
type Options struct {
	// Config selects the storage mode, retention, and persistence.
	Config config.StatsConfig
	// Registry receives the per-model Prometheus collectors. Required.
	Registry prometheus.Registerer
	// Log reports degraded startup (shared storage or persistence failing);
	// nil uses the logrus standard logger.
	Log logrus.FieldLogger
	// Notify receives pre-encoded JSON live-update events: one per recorded
	// attempt or rejection, a generic "stats-updated" for tool errors, and —
	// in shared mode — the events published by other replicas. It must not
	// block. nil discards them.
	Notify func(event []byte)
}

// New builds a Store and brings its storage online: in shared mode it
// subscribes to other replicas' updates, in file mode it restores the
// persisted snapshot. Storage failures degrade to process-local stats and
// are logged rather than returned, so the proxy always starts.
func New(opts Options) *Store {
	log := opts.Log
	if log == nil {
		log = logrus.StandardLogger()
	}
	st := newStore(opts.Registry, opts.Config, opts.Notify)
	switch st.storageMode() {
	case storageSharedFailed:
		log.WithError(st.redisInitErr).Warn("shared stats initialization failed; using process-local stats")
	case storageShared:
		st.redis.startUpdates(st.notify)
	case storageMetricsOnly, storageFile:
		if err := st.load(st.cfg.PersistFile); err != nil {
			log.WithError(err).Warn("stats persistence load failed; starting with empty stats")
		}
	}
	return st
}

// statsStorageMode is where dashboard stats live. It is fixed by newStore
// from configuration (a configured Redis URL clears PersistFile, so JSON
// persistence and Redis never coexist); the only runtime edge is Close
// shutting the Redis client, which leaves the mode unchanged.
//
//	configuration                    mode
//	no redis_url, no persist_file    storageMetricsOnly  (process counters and histograms)
//	no redis_url, persist_file       storageFile         (buckets + JSON snapshot)
//	redis_url, client created        storageShared       (Redis first, local fallback)
//	redis_url, init failed (sticky)  storageSharedFailed (local stats; activity APIs fail)
//
// Reads in storageShared fall back to the local model when Redis errors;
// since PersistFile is empty there, that fallback uses process counters and histograms.
type statsStorageMode uint8

const (
	storageMetricsOnly statsStorageMode = iota
	storageFile
	storageShared
	storageSharedFailed
)

func (m statsStorageMode) String() string {
	switch m {
	case storageMetricsOnly:
		return "metrics-only"
	case storageFile:
		return "file"
	case storageShared:
		return "shared"
	case storageSharedFailed:
		return "shared-failed"
	}
	return "statsStorageMode(" + strconv.Itoa(int(m)) + ")"
}

// storageMode derives the storage mode. The sticky init error takes
// precedence over the client, matching the activity readers' check order.
func (st *Store) storageMode() statsStorageMode {
	switch {
	case st.redisInitErr != nil:
		return storageSharedFailed
	case st.redis != nil:
		return storageShared
	case st.cfg.PersistFile != "":
		return storageFile
	}
	return storageMetricsOnly
}

// Token-type label values for llm_proxy_model_tokens_total.
const (
	tokenInput     = "input"
	tokenOutput    = "output"
	tokenCacheRead = "cache_read"
	tokenCacheWrit = "cache_write"
)

// StatusError is the status of an attempt that never reached an upstream
// HTTP response (dial error, timeout, cancellation).
const StatusError = "error"

// StatusRejected is the status of a request the proxy refused before any
// upstream dispatch; it appears in the inspection and failure feeds only.
const StatusRejected = "rejected"

// newStore builds the Store without touching storage state (no persisted
// snapshot load, no Redis subscription); New layers startup on top.
func newStore(reg prometheus.Registerer, cfg config.StatsConfig, notify func([]byte)) *Store {
	if cfg.RedisURL != "" {
		// Redis is the shared source of truth. Keeping a local JSON writer active
		// would make the file a competing, incomplete history in an HA rollout.
		cfg.PersistFile = ""
	}
	if notify == nil {
		notify = func([]byte) {}
	}
	st := &Store{
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "llm_proxy_model_requests_total",
			Help: "Upstream model requests, by backend, model, and upstream HTTP status ('error' for transport failures).",
		}, []string{"backend", "model", "status"}),
		ttft: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "llm_proxy_model_ttft_seconds",
			Help:    "Time from dispatch to the first upstream response byte.",
			Buckets: prometheus.ExponentialBuckets(0.001, 2, 17), // 1ms .. ~65s
		}, []string{"backend", "model"}),
		e2e: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "llm_proxy_model_e2e_seconds",
			Help:    "End-to-end request duration, dispatch to last byte delivered.",
			Buckets: prometheus.ExponentialBuckets(0.01, 2, 19), // 10ms .. ~73min
		}, []string{"backend", "model"}),
		tokens: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "llm_proxy_model_tokens_total",
			Help: "Tokens reported by upstream usage, by kind.",
		}, []string{"backend", "model", "type"}),
		through: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "llm_proxy_model_output_tokens_per_second",
			Help:    "Output-token throughput per completion (output tokens over the generation window).",
			Buckets: []float64{1, 2, 5, 10, 20, 30, 50, 75, 100, 150, 200, 300, 500},
		}, []string{"backend", "model"}),
		calls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "llm_proxy_model_tool_calls_total",
			Help: "Tool calls observed in upstream model responses.",
		}, []string{"backend", "model"}),
		errs: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "llm_proxy_model_tool_errors_total",
			Help: "Errored tool results (is_error) seen in later inbound requests.",
		}, []string{"backend", "model"}),
		statuses: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "llm_proxy_model_upstream_status_total",
			Help: "Non-2xx upstream replies by HTTP status; 'error' labels transport failures without an upstream status.",
		}, []string{"backend", "model", "status"}),
		models: make(map[string]*modelStats),
		cfg:    cfg,
		notify: notify,
	}
	if cfg.RedisURL != "" {
		st.redis, st.redisInitErr = newRedisStats(cfg.RedisURL, cfg.RedisKeyPrefix)
	}
	reg.MustRegister(st.requests, st.ttft, st.e2e, st.tokens, st.through, st.calls, st.errs, st.statuses)
	if st.storageMode() == storageFile && st.cfg.PersistInterval > 0 {
		st.startPersist()
	}
	return st
}

// UpstreamErrorEvent is one recent upstream failure for the dashboard's error
// feed: which backend/model failed, with what status and what the upstream
// (or transport) said about it.
type UpstreamErrorEvent struct {
	At        time.Time `json:"at"`
	Backend   string    `json:"backend"`
	Model     string    `json:"model"`
	Status    string    `json:"status"` // HTTP code as text; "error" = no response at all, "rejected" = refused by the proxy before dispatch
	Message   string    `json:"message,omitempty"`
	RequestID string    `json:"request_id,omitempty"`
}

// InspectedRequest is one recent upstream attempt available to the admin
// dashboard. Request bodies are deliberately not retained: prompts, tool
// inputs, credentials, and other client data must not become dashboard data.
// Shapes records only each body's key/type structure, never a value.
type InspectedRequest struct {
	ID             string    `json:"id"`
	At             time.Time `json:"at"`
	ProxyRequestID string    `json:"proxy_request_id,omitempty"`
	Backend        string    `json:"backend"`
	Model          string    `json:"model"`
	Kind           string    `json:"kind,omitempty"`
	Status         string    `json:"status"`
	Error          string    `json:"error,omitempty"`
	// Shapes is the key/type structure of this attempt's request and response
	// on both sides of the translation, plus the structural diff at each hop.
	// It never carries a value; see ShapeTrace.
	Shapes *ShapeTrace `json:"shapes,omitempty"`
}

// withoutShapes returns a shallow copy without the request's shape trees, for
// payloads that only need identity and outcome (live dashboard events).
func (req InspectedRequest) withoutShapes() InspectedRequest {
	req.Shapes = nil
	return req
}

// maxRecentErrors caps each recent failure or inspection feed.
const maxRecentErrors = 50

func (st *Store) recordRequest(req InspectedRequest) {
	if req.ID == "" {
		return
	}
	st.recentMu.Lock()
	defer st.recentMu.Unlock()
	st.inspected = append(st.inspected, req)
	if n := len(st.inspected); n > maxRecentErrors {
		st.inspected = st.inspected[n-maxRecentErrors:]
	}
}

// localRequests returns a copy of the newest-first inspected request ring.
func (st *Store) localRequests() []InspectedRequest {
	st.recentMu.Lock()
	defer st.recentMu.Unlock()
	return newestFirst(st.inspected)
}

// localRequest finds one request in the process-local inspection ring.
func (st *Store) localRequest(id string) (InspectedRequest, bool) {
	st.recentMu.Lock()
	defer st.recentMu.Unlock()
	for i := len(st.inspected) - 1; i >= 0; i-- {
		if st.inspected[i].ID == id {
			return st.inspected[i], true
		}
	}
	return InspectedRequest{}, false
}

// localUpstreamErrors returns a copy of the newest-first recent failure ring.
func (st *Store) localUpstreamErrors() []UpstreamErrorEvent {
	st.recentMu.Lock()
	defer st.recentMu.Unlock()
	return newestFirst(st.recent)
}

// newestFirst copies an oldest-first ring in reverse order.
func newestFirst[T any](ring []T) []T {
	out := make([]T, 0, len(ring))
	for i := len(ring) - 1; i >= 0; i-- {
		out = append(out, ring[i])
	}
	return out
}

// ---------------------------------------------------------------------------
// Time-bucketed in-memory model (persistence-backed)

// ttftEdges and tpsEdges are the fixed histogram edges used by the
// time-bucketed latency / throughput distributions. e2e reuses the ttft
// edges (same latency distribution, different measurement window).
var ttftEdges = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 25, 60, math.Inf(1)}
var e2eEdges = ttftEdges
var tpsEdges = []float64{1, 2, 5, 10, 20, 50, 100, 200, 500, math.Inf(1)}

// bucket holds the counters and fixed-edge histograms for one 5-minute window.
type bucket struct {
	WindowStart       time.Time         `json:"window_start"`
	Requests          uint64            `json:"requests"`
	Successes         uint64            `json:"successes"`
	TTFTBuckets       []uint64          `json:"ttft_buckets"`
	E2EBuckets        []uint64          `json:"e2e_buckets"`
	ThroughputBuckets []uint64          `json:"throughput_buckets"`
	TokensIn          uint64            `json:"tokens_in"`
	TokensOut         uint64            `json:"tokens_out"`
	CacheRead         uint64            `json:"cache_read"`
	CacheWrite        uint64            `json:"cache_write"`
	ToolCalls         uint64            `json:"tool_calls"`
	ToolErrors        uint64            `json:"tool_errors"`
	StatusCodes       map[string]uint64 `json:"status_codes,omitempty"` // non-2xx replies by HTTP status
}

// newBucket returns an empty window with zeroed histograms.
func newBucket(win int64) *bucket {
	return &bucket{
		WindowStart:       time.Unix(win*300, 0).UTC(),
		TTFTBuckets:       make([]uint64, len(ttftEdges)),
		E2EBuckets:        make([]uint64, len(e2eEdges)),
		ThroughputBuckets: make([]uint64, len(tpsEdges)),
	}
}

// modelStats holds the cumulative counters and 5-minute bucket ring for one
// (backend, model) pair. The key is backend\x00model, matching the registry.
type modelStats struct {
	mu         sync.Mutex
	requests   uint64
	successes  uint64
	tokensIn   uint64
	tokensOut  uint64
	cacheRead  uint64
	cacheWrite uint64
	statuses   map[string]uint64
	toolCalls  uint64
	toolErrors uint64
	buckets    map[int64]*bucket
	lastEvict  evictionMark
	// Only changed models need to read their histograms on the next snapshot.
	ttft, e2e, through prometheus.Histogram
	summary            *ModelStat
	summaryCutoff      int64
}

// evictionMark is the retention-sweep latch of one modelStats: the index of
// the 5-minute window that last ran eviction. Its states are "swept window w"
// for every w; the zero value doubles as "never swept" (window 0 is 1970).
//
//	state      event              next state
//	swept(w)   claim(v), v == w   swept(w)  (no sweep: this window already ran)
//	swept(w)   claim(v), v != w   swept(v)  (caller sweeps)
//
// Callers must hold modelStats.mu.
type evictionMark int64

// claim transitions the mark to window win and reports whether the caller
// should sweep expired buckets now.
func (m *evictionMark) claim(win int64) bool {
	if int64(*m) == win {
		return false
	}
	*m = evictionMark(win)
	return true
}

// histIndex returns the histogram bucket index for v given ascending edges
// ending in +Inf.
func histIndex(edges []float64, v float64) int {
	for i, e := range edges {
		if v <= e {
			return i
		}
	}
	return len(edges) - 1
}

// RecordToolErrors attributes n errored tool results to the current bucket
// of the given backend/model (the turn in which the error surfaces).
// Non-positive n is ignored.
func (st *Store) RecordToolErrors(backend, model string, n int64) {
	if n <= 0 {
		return
	}
	key := backend + "\x00" + model
	ms := st.modelFor(key)
	ms.mu.Lock()
	st.errs.WithLabelValues(backend, model).Add(float64(n))
	now := time.Now()
	ms.summary = nil
	ms.toolErrors += uint64(n)
	b := ms.bucketForLocked(now.Unix() / 300)
	b.ToolErrors += uint64(n)
	st.evictLocked(ms, now)
	ms.mu.Unlock()
	if st.storageMode() == storageShared {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_ = st.redis.recordToolErrors(ctx, backend, model, n, now, st.cfg.RetentionDays)
		cancel()
	}
	st.notify(updatedEvent)
}

func (st *Store) modelFor(key string) *modelStats {
	st.mu.RLock()
	ms, ok := st.models[key]
	st.mu.RUnlock()
	if ok {
		return ms
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if ms, ok = st.models[key]; ok {
		return ms
	}
	ms = &modelStats{buckets: map[int64]*bucket{}, statuses: map[string]uint64{}}
	st.models[key] = ms
	st.ordered = nil
	return ms
}

func (ms *modelStats) bucketForLocked(win int64) *bucket {
	b, ok := ms.buckets[win]
	if !ok {
		b = newBucket(win)
		ms.buckets[win] = b
	}
	if b.StatusCodes == nil { // snapshots from older versions may lack the map
		b.StatusCodes = map[string]uint64{}
	}
	return b
}

// evictLocked must be called with ms.mu held. Lifetime counters survive eviction.
func (st *Store) evictLocked(ms *modelStats, now time.Time) {
	if st.cfg.RetentionDays <= 0 {
		return
	}
	if !ms.lastEvict.claim(now.Unix() / 300) {
		return
	}
	cutoff := retentionCutoff(now, st.cfg.RetentionDays)
	for win := range ms.buckets {
		if win < cutoff {
			delete(ms.buckets, win)
		}
	}
}
