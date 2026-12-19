package stats

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// Time-series API

// Point is one timestamped value in a time series; TS is RFC 3339.
type Point struct {
	TS    string  `json:"ts"`
	Value float64 `json:"value"`
}

// SeriesSet holds the fleet-wide series returned by GET /api/stats.
type SeriesSet struct {
	Requests      []Point `json:"requests"`
	SuccessRate   []Point `json:"success_rate"`
	TTFTP50       []Point `json:"ttft_p50"`
	E2EP50        []Point `json:"e2e_p50"`
	ThroughputP50 []Point `json:"throughput_p50"`
	TokensIn      []Point `json:"tokens_in"`
	TokensOut     []Point `json:"tokens_out"`
	ToolCalls     []Point `json:"tool_calls"`
	ToolErrors    []Point `json:"tool_errors"`
}

// ScopedSeries carries the same fleet-wide series, restricted to one
// optional backend (and optionally model), plus the models with retained
// history in that scope.
type ScopedSeries struct {
	Series SeriesSet `json:"series"`
	Models []string  `json:"models"`
}

var seriesRangeBuckets = map[string]time.Duration{
	"1h":  3 * time.Minute,
	"6h":  15 * time.Minute,
	"24h": time.Hour,
	"7d":  6 * time.Hour,
}

var seriesRangePoints = map[string]int{
	"1h":  20,
	"6h":  24,
	"24h": 24,
	"7d":  28,
}

// Series aggregates retained buckets into fleet-wide series for the given
// range (1h, 6h, 24h, or 7d), as of now, and lists the models with retained
// history. The current 5-minute bucket is always included, even when it
// began before the requested range. An unknown range returns an error.
func (st *Store) Series(rng string, now time.Time) (SeriesSet, []string, error) {
	series, err := st.SeriesFor(rng, now, "", "")
	if err != nil {
		return SeriesSet{}, nil, err
	}
	return series.Series, series.Models, nil
}

// SeriesFor aggregates the same buckets as Series while filtering rows by
// backend and model. Empty selectors mean "all"; this is the shared core for
// fleet, provider, and model histories.
func (st *Store) SeriesFor(rng string, now time.Time, backendName, modelName string) (ScopedSeries, error) {
	scope := seriesScope{backendName, modelName}
	dur, ok := seriesRangeBuckets[rng]
	if !ok {
		return ScopedSeries{}, fmt.Errorf("unknown range %q; supported ranges: 1h, 6h, 24h, 7d", rng)
	}
	n := seriesRangePoints[rng]
	current := now.Truncate(5 * time.Minute)
	end := current.Add(dur)
	start := end.Add(-time.Duration(n) * dur)

	aggs := make([]bucketAggregate, n)
	for i := range aggs {
		aggs[i] = newBucketAggregate()
	}
	modelSet := make(map[string]struct{})

	cutoff := retentionCutoff(now, st.cfg.RetentionDays)
	// Read only the selected rows. Local buckets are borrowed under their
	// model lock, so no persistence snapshot, deep copy or sort is needed.
	add := func(name string, b *bucket) {
		if b.WindowStart.Unix()/300 < cutoff {
			return
		}
		modelSet[name] = struct{}{}
		if b.WindowStart.Before(start) || !b.WindowStart.Before(end) {
			return
		}
		aggs[int(b.WindowStart.Sub(start)/dur)].add(*b)
	}
	var shared map[string]modelSnapshot
	if st.storageMode() == storageShared {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		shared, _ = st.redis.loadScopedModels(ctx, scope)
		cancel()
	}
	if shared != nil {
		for key, model := range shared {
			name, _ := scope.match(key)
			for i := range model.Buckets {
				add(name, &model.Buckets[i])
			}
		}
	} else {
		st.visitSeries(scope, start, end, cutoff, add)
	}

	scopedModels := make([]string, 0, len(modelSet))
	for model := range modelSet {
		scopedModels = append(scopedModels, model)
	}
	sort.Strings(scopedModels)

	series := SeriesSet{
		Requests:      make([]Point, 0, n),
		SuccessRate:   make([]Point, 0, n),
		TTFTP50:       make([]Point, 0, n),
		E2EP50:        make([]Point, 0, n),
		ThroughputP50: make([]Point, 0, n),
		TokensIn:      make([]Point, 0, n),
		TokensOut:     make([]Point, 0, n),
		ToolCalls:     make([]Point, 0, n),
		ToolErrors:    make([]Point, 0, n),
	}
	for i := 0; i < n; i++ {
		ts := start.Add(time.Duration(i) * dur).Format(time.RFC3339)
		a := aggs[i]
		series.Requests = append(series.Requests, Point{TS: ts, Value: float64(a.Requests)})
		series.SuccessRate = append(series.SuccessRate, Point{TS: ts, Value: ratio(a.Successes, a.Requests)})
		series.TokensIn = append(series.TokensIn, Point{TS: ts, Value: float64(a.TokensIn)})
		series.TokensOut = append(series.TokensOut, Point{TS: ts, Value: float64(a.TokensOut)})
		series.ToolCalls = append(series.ToolCalls, Point{TS: ts, Value: float64(a.ToolCalls)})
		series.ToolErrors = append(series.ToolErrors, Point{TS: ts, Value: float64(a.ToolErrors)})
		series.TTFTP50 = append(series.TTFTP50, Point{TS: ts, Value: histogramQuantile(0.5, ttftEdges, a.TTFTBuckets, 0)})
		series.E2EP50 = append(series.E2EP50, Point{TS: ts, Value: histogramQuantile(0.5, e2eEdges, a.E2EBuckets, 0)})
		series.ThroughputP50 = append(series.ThroughputP50, Point{TS: ts, Value: histogramQuantile(0.5, tpsEdges, a.ThroughputBuckets, 0)})
	}
	return ScopedSeries{Series: series, Models: scopedModels}, nil
}

type seriesScope struct{ backend, model string }

func (s seriesScope) match(key string) (string, bool) {
	backend, model, ok := strings.Cut(key, "\x00")
	return model, ok && (s.backend == "" || s.backend == backend) && (s.model == "" || s.model == model)
}

func (st *Store) visitSeries(scope seriesScope, start, end time.Time, cutoff int64, add func(string, *bucket)) {
	first := max(cutoff, start.Unix()/300)
	last := (end.Unix() - 1) / 300
	st.mu.RLock()
	defer st.mu.RUnlock()
	for key, ms := range st.models {
		name, ok := scope.match(key)
		if !ok {
			continue
		}
		ms.mu.Lock()
		if int64(len(ms.buckets)) <= last-first+1 {
			for _, b := range ms.buckets {
				add(name, b)
			}
		} else {
			found := false
			for win := first; win <= last; win++ {
				if b := ms.buckets[win]; b != nil {
					add(name, b)
					found = true
				}
			}
			// The model picker includes retained history outside the selected range.
			if !found {
				for win, b := range ms.buckets {
					if win >= cutoff {
						add(name, b)
						break
					}
				}
			}
		}
		ms.mu.Unlock()
	}
}
