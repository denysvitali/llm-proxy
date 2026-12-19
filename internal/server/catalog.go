package server

import (
	"context"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/denysvitali/llm-proxy/internal/backend"
	"github.com/sirupsen/logrus"
)

type cachedCatalog struct {
	models    []string
	index     map[string]struct{}
	expires   time.Time
	fetchedAt time.Time
	lastWarn  time.Time
}

// catalogEntryState classifies one backend's cache slot at a point in time.
// get() and fetch() act on it:
//
//	fresh          → serve entry, no fetch
//	stale-servable → refresh; on fetch failure serve the entry and warn
//	expired        → refresh; on fetch failure propagate (beyond max staleness)
//	failed-held    → return the held error until catalogFailureTTL elapses
//	cold           → refresh; on fetch failure hold the error
//
// A successful fetch moves any state to fresh and clears the held failure.
// A failure is only held when no entry exists, so it never shadows an entry.
type catalogEntryState int

const (
	catalogCold catalogEntryState = iota
	catalogFresh
	catalogStaleServable
	catalogExpired
	catalogFailedHeld
)

func (s catalogEntryState) String() string {
	switch s {
	case catalogCold:
		return "cold"
	case catalogFresh:
		return "fresh"
	case catalogStaleServable:
		return "stale-servable"
	case catalogExpired:
		return "expired"
	case catalogFailedHeld:
		return "failed-held"
	default:
		return "unknown"
	}
}

// needsRefresh reports whether a lookup in this state must fetch.
func (s catalogEntryState) needsRefresh() bool {
	return s == catalogCold || s == catalogStaleServable || s == catalogExpired
}

// classifyCatalog orders the checks exactly as lookups do: a fresh entry wins,
// a non-fresh entry is aged, and a held failure only applies without an entry.
func classifyCatalog(entry cachedCatalog, hasEntry bool, failure catalogFailure, hasFailure bool, now time.Time) catalogEntryState {
	switch {
	case hasEntry && now.Before(entry.expires):
		return catalogFresh
	case hasEntry:
		return entry.staleness(now)
	case hasFailure && now.Before(failure.until):
		return catalogFailedHeld
	default:
		return catalogCold
	}
}

// staleness ages an entry from when it was last refreshed, ignoring its
// expiry: stale-servable under catalogMaxStaleness, expired beyond it.
func (e cachedCatalog) staleness(now time.Time) catalogEntryState {
	if now.Sub(e.fetchedAt) < catalogMaxStaleness {
		return catalogStaleServable
	}
	return catalogExpired
}

// catalogRefreshState tracks one shared refresh attempt:
//
//	running --publish(not canceled)--> published  (waiters return its result)
//	running --publish(canceled)------> abandoned  (waiters retry themselves)
//	running --finish (panic, no publish)--> abandoned
//
// finish always closes done; waiters read the state only after done closes.
type catalogRefreshState int

const (
	catalogRefreshRunning catalogRefreshState = iota
	catalogRefreshPublished
	catalogRefreshAbandoned
)

func (s catalogRefreshState) String() string {
	switch s {
	case catalogRefreshRunning:
		return "running"
	case catalogRefreshPublished:
		return "published"
	case catalogRefreshAbandoned:
		return "abandoned"
	default:
		return "unknown"
	}
}

// catalogRefresh shares one attempt among callers for the same backend.
// Closing done publishes the result. A canceled initiator leaves the attempt
// abandoned so healthy waiters can refresh using their own contexts.
type catalogRefresh struct {
	done  chan struct{}
	entry cachedCatalog
	err   error
	state catalogRefreshState
}

func newCatalogRefresh() *catalogRefresh {
	return &catalogRefresh{done: make(chan struct{}), state: catalogRefreshRunning}
}

// publish records the leader's result. A canceled leader abandons the attempt.
func (r *catalogRefresh) publish(entry cachedCatalog, err error, canceled bool) {
	if r.state != catalogRefreshRunning {
		return
	}
	r.entry, r.err = entry, err
	if canceled {
		r.state = catalogRefreshAbandoned
	} else {
		r.state = catalogRefreshPublished
	}
}

// finish releases waiters; an attempt that never published (the provider
// panicked) is abandoned. Callers hold catalogCache.mu.
func (r *catalogRefresh) finish() {
	if r.state == catalogRefreshRunning {
		r.state = catalogRefreshAbandoned
	}
	close(r.done)
}

// shouldRetry reports whether a waiter must run its own lookup again.
func (r *catalogRefresh) shouldRetry() bool {
	return r.state != catalogRefreshPublished
}

const (
	// catalogTTL is how long a fetched model list is considered fresh.
	catalogTTL = time.Minute
	// catalogMaxStaleness is the upper bound on how long a stale catalog
	// entry may be served while a backend's /models endpoint is failing (10x
	// the TTL). Beyond it the refresh error propagates so a permanently
	// broken catalog endpoint does not go unnoticed.
	catalogMaxStaleness = 10 * catalogTTL
	// catalogStaleWarnInterval throttles the "serving stale catalog" warning
	// to one line per backend per interval; without it every request past the
	// TTL logs while the endpoint is failing.
	catalogStaleWarnInterval = 5 * time.Minute
	// catalogFailureTTL holds a failed fetch with no usable cache, so a
	// backend with a dead credential is not re-queried by every request
	// that scans catalogs for routing.
	catalogFailureTTL = 30 * time.Second
	// catalogFailureWarnInterval throttles "catalog fetch failed" warnings to
	// one line per backend per interval.
	catalogFailureWarnInterval = 5 * time.Minute
)

type catalogFailure struct {
	err   error
	until time.Time
}

// catalogCache owns model discovery state shared by routing and HTTP catalogs.
// Its zero value is ready for use. Entries remain fresh for catalogTTL; an
// expired entry can survive refresh failures up to catalogMaxStaleness.
type catalogCache struct {
	mu      sync.Mutex
	entries map[string]cachedCatalog
	refresh map[string]*catalogRefresh
	ttl     time.Duration
	// failures caches recent fetch errors; failureWarned throttles warnings.
	failures      map[string]catalogFailure
	failureWarned map[string]time.Time
}

func newCatalogCache() catalogCache {
	return catalogCache{entries: map[string]cachedCatalog{}, ttl: catalogTTL}
}

func (s *Server) catalog(ctx context.Context, b backend.Backend) ([]string, error) {
	return s.catalogs.get(ctx, b, s.log)
}

// backendCatalog shares the routing cache with model-list and overview APIs.
func (s *Server) backendCatalog(ctx context.Context, b backend.Backend) ([]string, error) {
	return s.catalog(ctx, b)
}

// get returns b's catalog. A fresh entry is returned as is. A stale entry
// still within catalogMaxStaleness is returned immediately while one detached
// refresh runs in the background, so callers never wait on an upstream
// /models endpoint for a catalog they already have. Cold and over-age entries
// refresh synchronously, owned by the calling request.
func (c *catalogCache) get(ctx context.Context, b backend.Backend, log logrus.FieldLogger) ([]string, error) {
	entry, err := c.lookup(ctx, b, log)
	return entry.models, err
}

// lookup publishes the original list and its routing index together. Readers
// holding a stale list always see the aliases from that same generation.
func (c *catalogCache) lookup(ctx context.Context, b backend.Backend, log logrus.FieldLogger) (cachedCatalog, error) {
	name := b.Name()
	for {
		if err := ctx.Err(); err != nil {
			return cachedCatalog{}, err
		}
		c.mu.Lock()
		if c.entries == nil {
			c.entries = make(map[string]cachedCatalog)
		}
		if c.refresh == nil {
			c.refresh = make(map[string]*catalogRefresh)
		}
		if c.ttl <= 0 {
			c.ttl = catalogTTL
		}
		cached, ok := c.entries[name]
		failed, held := c.failures[name]
		running := c.refresh[name]
		switch classifyCatalog(cached, ok, failed, held, time.Now()) {
		case catalogFresh:
			c.mu.Unlock()
			return cached, nil
		case catalogFailedHeld:
			c.mu.Unlock()
			return cachedCatalog{}, failed.err
		case catalogStaleServable:
			if running == nil {
				running = newCatalogRefresh()
				c.refresh[name] = running
				go c.refreshInBackground(ctx, b, log, running, cached)
			}
			c.mu.Unlock()
			return cached, nil
		}
		if running != nil {
			c.mu.Unlock()
			select {
			case <-ctx.Done():
				return cachedCatalog{}, ctx.Err()
			case <-running.done:
			}
			if err := ctx.Err(); err != nil {
				return cachedCatalog{}, err
			}
			if running.shouldRetry() {
				continue
			}
			return running.entry, running.err
		}
		running = newCatalogRefresh()
		c.refresh[name] = running
		c.mu.Unlock()
		// The initiating request owns this synchronous fetch. Cancellation
		// never detaches provider work from the request that started it.
		return c.runRefresh(ctx, b, log, running, cached, ok)
	}
}

// catalogBackgroundRefreshTimeout bounds a stale-while-revalidate refresh,
// which outlives the request that triggered it.
const catalogBackgroundRefreshTimeout = 30 * time.Second

// refreshInBackground revalidates a stale-servable entry detached from the
// triggering request. A provider panic is logged instead of crashing the
// process; waiters are released either way.
func (c *catalogCache) refreshInBackground(ctx context.Context, b backend.Backend, log logrus.FieldLogger, running *catalogRefresh, cached cachedCatalog) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), catalogBackgroundRefreshTimeout)
	defer cancel()
	defer func() {
		if r := recover(); r != nil {
			log.WithField("backend", b.Name()).WithField("panic", r).Error("background catalog refresh panicked")
		}
	}()
	_, _ = c.runRefresh(ctx, b, log, running, cached, true)
}

// runRefresh performs one claimed refresh attempt, publishes its result to
// waiters, and holds a failure when there is no entry to fall back on.
func (c *catalogCache) runRefresh(ctx context.Context, b backend.Backend, log logrus.FieldLogger, running *catalogRefresh, cached cachedCatalog, hasCached bool) (cachedCatalog, error) {
	name := b.Name()
	// Also release waiters if provider code panics. The panic continues to
	// the caller; the attempt is abandoned unless a result was published.
	defer func() {
		c.mu.Lock()
		delete(c.refresh, name)
		running.finish()
		c.mu.Unlock()
	}()
	entry, err := c.fetch(ctx, b, log, cached, hasCached)
	running.publish(entry, err, ctx.Err() != nil)
	if running.err != nil && !running.shouldRetry() && !hasCached {
		c.mu.Lock()
		if c.failures == nil {
			c.failures = make(map[string]catalogFailure)
		}
		c.failures[name] = catalogFailure{err: running.err, until: time.Now().Add(catalogFailureTTL)}
		c.mu.Unlock()
	}
	return running.entry, running.err
}

// catalogsFor looks up several backends' catalogs concurrently, preserving
// order; one slow backend no longer serializes the others.
func (s *Server) catalogsFor(ctx context.Context, bs []backend.Backend) []catalogLookup {
	out := make([]catalogLookup, len(bs))
	var wg sync.WaitGroup
	for i, b := range bs {
		wg.Go(func() {
			models, err := s.catalog(ctx, b)
			out[i] = catalogLookup{models: models, err: err}
		})
	}
	wg.Wait()
	return out
}

type catalogLookup struct {
	models []string
	err    error
}

// sorted returns a sorted copy of the models, leaving the shared cache intact.
func (l catalogLookup) sorted() ([]string, error) {
	if l.err != nil {
		return nil, l.err
	}
	out := slices.Clone(l.models)
	slices.Sort(out)
	return out, nil
}

func (c *catalogCache) fetch(ctx context.Context, b backend.Backend, log logrus.FieldLogger, cached cachedCatalog, hasCached bool) (cachedCatalog, error) {
	models, err := b.Models(ctx)
	if contextErr := ctx.Err(); contextErr != nil {
		return cachedCatalog{}, contextErr
	}
	now := time.Now()
	if err != nil {
		if hasCached && c.serveStale(b.Name(), log, cached, now) {
			return cached, nil
		}
		return cachedCatalog{}, err
	}

	entry := cachedCatalog{models: models, index: indexModels(models), fetchedAt: now}
	c.mu.Lock()
	entry.expires = now.Add(catalogJitter(c.ttl))
	delete(c.failures, b.Name())
	c.entries[b.Name()] = entry
	c.mu.Unlock()
	return entry, nil
}

// serveStale decides whether a cached catalog may answer for a failing
// backend /models, logging the decision (stale serving at most once per
// catalogStaleWarnInterval).
func (c *catalogCache) serveStale(name string, log logrus.FieldLogger, cached cachedCatalog, now time.Time) bool {
	// Age is measured from when the entry was last refreshed.
	age := now.Sub(cached.fetchedAt)
	entry := log.WithField("backend", name).WithField("age", age.Round(time.Second))
	if cached.staleness(now) != catalogStaleServable {
		entry.Warn("stale model catalog exceeds maximum age; propagating backend error")
		return false
	}
	if now.Sub(cached.lastWarn) >= catalogStaleWarnInterval {
		c.mu.Lock()
		if existing, still := c.entries[name]; still {
			existing.lastWarn = now
			c.entries[name] = existing
		}
		c.mu.Unlock()
		entry.Warn("serving stale model catalog; backend /models is failing")
	}
	return true
}

// catalogJitter stretches a TTL by up to ±10% so several backends refreshed
// around the same moment do not re-fetch in lockstep forever after.
func catalogJitter(ttl time.Duration) time.Duration {
	spread := ttl / 10
	if spread <= 0 {
		return ttl
	}
	return ttl + time.Duration(rand.Int64N(int64(2*spread)+1)) - spread
}

// shouldWarnFailure reports whether a catalog failure for name should be
// logged at warning level now, claiming the slot for this interval.
func (c *catalogCache) shouldWarnFailure(name string, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failureWarned == nil {
		c.failureWarned = make(map[string]time.Time)
	}
	if last, ok := c.failureWarned[name]; ok && now.Sub(last) < catalogFailureWarnInterval {
		return false
	}
	c.failureWarned[name] = now
	return true
}

// logCatalogFailure reports a failed catalog lookup. A caller that went away
// is not a backend failure, and repeated failures of one backend log at
// warning level once per catalogFailureWarnInterval.
func (s *Server) logCatalogFailure(ctx context.Context, name string, err error) {
	entry := s.log.WithError(err).WithField("backend", name)
	if ctx.Err() != nil {
		entry.Debug("catalog fetch abandoned; caller canceled")
		return
	}
	if !s.catalogs.shouldWarnFailure(name, time.Now()) {
		entry.Debug("catalog fetch failed")
		return
	}
	entry.Warn("catalog fetch failed")
}
