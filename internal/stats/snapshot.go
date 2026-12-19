package stats

import (
	"context"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// ---------------------------------------------------------------------------
// Aggregation for /stats and the dashboard

// ModelStat is one backend/model row of the stats summary. Latency fields
// are seconds, throughput tokens/second.
type ModelStat struct {
	Backend          string            `json:"backend"`
	Model            string            `json:"model"`
	Requests         uint64            `json:"requests"`
	Successes        uint64            `json:"successes"`
	Uptime           float64           `json:"uptime"` // successful / total requests
	TTFT             Percentiles       `json:"ttft_seconds"`
	E2E              Percentiles       `json:"e2e_seconds"`
	Throughput       Percentiles       `json:"throughput_tps"`
	InputTokens      uint64            `json:"input_tokens"`
	OutputTokens     uint64            `json:"output_tokens"`
	CacheReadTokens  uint64            `json:"cache_read_tokens"`
	CacheWriteTokens uint64            `json:"cache_write_tokens"`
	CacheRate        float64           `json:"cache_rate"` // cached input / total input
	ToolCalls        uint64            `json:"tool_calls"`
	ToolErrors       uint64            `json:"tool_errors"`
	ToolErrorRate    float64           `json:"tool_error_rate"`
	StatusCodes      map[string]uint64 `json:"status_codes,omitempty"` // non-2xx replies by HTTP status
}

// Percentiles carries p50/p90/p99 of one distribution in its source unit.
type Percentiles struct {
	P50 float64 `json:"p50"`
	P90 float64 `json:"p90"`
	P99 float64 `json:"p99"`
}

// Snapshot aggregates the per-model summary served by /stats and the
// dashboard, sorted by backend then model. Redis and JSON preserve lifetime
// counters with retained latency windows; otherwise use process-lifetime
// counters and Prometheus latency observations.
func (st *Store) Snapshot() []ModelStat {
	mode := st.storageMode()
	if mode == storageShared {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if snapshot, err := st.redis.snapshot(ctx, st.cfg.RetentionDays); err == nil {
			return snapshot
		}
	}
	if mode == storageFile {
		return st.snapshotFromBuckets()
	}
	return st.localSnapshot(-1)
}

type modelEntry struct {
	key   string
	stats *modelStats
}

// orderedModels avoids sorting on every dashboard poll and releases the
// store lock before reading any histograms. Keys are backend NUL model.
func (st *Store) orderedModels() []modelEntry {
	st.mu.RLock()
	entries := st.ordered
	st.mu.RUnlock()
	if entries != nil {
		return entries
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.ordered == nil {
		entries = make([]modelEntry, 0, len(st.models))
		for key, ms := range st.models {
			if strings.Contains(key, "\x00") {
				entries = append(entries, modelEntry{key, ms})
			}
		}
		slices.SortFunc(entries, func(a, b modelEntry) int { return strings.Compare(a.key, b.key) })
		st.ordered = entries
	}
	return st.ordered
}

// A negative cutoff selects process-lifetime Prometheus histograms. File
// summaries use retained windows and must expire even without a new write.
func (st *Store) localSnapshot(cutoff int64) []ModelStat {
	entries := st.orderedModels()
	out := make([]ModelStat, 0, len(entries))
	for _, entry := range entries {
		ms := entry.stats
		ms.mu.Lock()
		if ms.summary == nil || ms.summaryCutoff != cutoff {
			stat := ms.countersLocked().stat(entry.key)
			if cutoff >= 0 {
				agg := newBucketAggregate()
				for win, b := range ms.buckets {
					if win >= cutoff {
						agg.add(*b)
					}
				}
				agg.setPercentiles(&stat)
			} else {
				stat.TTFT = metricPercentiles(ms.ttft)
				stat.E2E = metricPercentiles(ms.e2e)
				stat.Throughput = metricPercentiles(ms.through)
			}
			ms.summary, ms.summaryCutoff = &stat, cutoff
		}
		stat := *ms.summary
		ms.mu.Unlock()
		stat.StatusCodes = maps.Clone(stat.StatusCodes)
		out = append(out, stat)
	}

	return out
}

func metricPercentiles(h prometheus.Histogram) Percentiles {
	if h == nil {
		return Percentiles{}
	}
	var m dto.Metric
	if err := h.Write(&m); err != nil {
		return Percentiles{}
	}
	return percentilesOf(m.Histogram)
}

func ratio(num, den uint64) float64 {
	if den == 0 {
		return 0
	}
	return float64(num) / float64(den)
}

// percentilesOf derives p50/p90/p99 from a Prometheus histogram's cumulative
// buckets; histograms with no samples yield zeros.
func percentilesOf(h *dto.Histogram) Percentiles {
	if h == nil || h.GetSampleCount() == 0 {
		return Percentiles{}
	}
	return Percentiles{
		P50: bucketQuantile(0.50, h),
		P90: bucketQuantile(0.90, h),
		P99: bucketQuantile(0.99, h),
	}
}

// bucketQuantile interpolates q inside the histogram's cumulative buckets,
// mirroring Prometheus's histogram_quantile: upper bound of the bucket where
// the rank falls, linearly interpolated against the previous bound.
func bucketQuantile(q float64, h *dto.Histogram) float64 {
	if h == nil || h.GetSampleCount() == 0 {
		return 0
	}
	buckets := h.GetBucket()
	// Preserve the previous implicit-overflow behavior: fall back to the
	// mean above the last bucket and interpolate within explicit samples.
	if len(buckets) == 0 {
		return 0
	}
	count := buckets[len(buckets)-1].GetCumulativeCount()
	if q*float64(h.GetSampleCount()) > float64(count) {
		return h.GetSampleSum() / float64(h.GetSampleCount())
	}
	rank := q * float64(count)
	var prev, bound float64
	for _, b := range buckets {
		cum, upper := float64(b.GetCumulativeCount()), b.GetUpperBound()
		if cum >= rank {
			if math.IsInf(upper, 1) || cum == prev {
				return bound
			}
			return bound + (upper-bound)*((rank-prev)/(cum-prev))
		}
		prev, bound = cum, upper
	}
	return 0
}

// histogramQuantile computes q from per-bucket counts (NOT cumulative) and
// fixed edges, linearly interpolating inside the rank's bucket the way
// Prometheus's histogram_quantile does. If the rank falls beyond the last
// explicit edge, the remaining mass sits in the implicit +Inf bucket and the
// mean is returned instead of 0 (sum must be supplied for that case).
func histogramQuantile(q float64, edges []float64, counts []uint64, sum float64) float64 {
	var total uint64
	for _, c := range counts {
		total += c
	}
	rank := q * float64(total)
	if rank <= 0 {
		return 0
	}
	var prev, prevBound float64
	for i, c := range counts {
		cum := prev + float64(c)
		bound := edges[i]
		if cum >= rank {
			if math.IsInf(bound, 1) {
				return prevBound
			}
			if cum == prev {
				return bound
			}
			share := (rank - prev) / (cum - prev)
			return prevBound + (bound-prevBound)*share
		}
		prev = cum
		prevBound = bound
	}
	// Rank sits in the implicit +Inf bucket; fall back to the mean.
	if total > 0 {
		return sum / float64(total)
	}
	return 0
}

// percentilesFromCounts derives p50/p90/p99 from per-bucket counts.
func percentilesFromCounts(counts []uint64, edges []float64) Percentiles {
	var total uint64
	for _, c := range counts {
		total += c
	}
	if total == 0 {
		return Percentiles{}
	}
	return Percentiles{
		P50: histogramQuantile(0.50, edges, counts, 0),
		P90: histogramQuantile(0.90, edges, counts, 0),
		P99: histogramQuantile(0.99, edges, counts, 0),
	}
}

func (st *Store) snapshotFromBuckets() []ModelStat {
	return st.localSnapshot(retentionCutoff(time.Now(), st.cfg.RetentionDays))
}

func summarizeModels(models map[string]modelSnapshot, retentionDays int, now time.Time) []ModelStat {
	out := make([]ModelStat, 0, len(models))
	cutoff := retentionCutoff(now, retentionDays)
	for key, model := range models {
		if !strings.Contains(key, "\x00") {
			continue
		}
		stat := model.stat(key)
		agg := newBucketAggregate()
		for _, b := range model.Buckets {
			if b.WindowStart.Unix()/300 >= cutoff {
				agg.add(b)
			}
		}
		agg.setPercentiles(&stat)
		out = append(out, stat)
	}
	sortModelStats(out)
	return out
}

func (model modelSnapshot) stat(key string) ModelStat {
	backend, name, _ := strings.Cut(key, "\x00")
	stat := ModelStat{
		Backend: backend, Model: name, Requests: model.Requests, Successes: model.Successes,
		InputTokens: model.TokensIn, OutputTokens: model.TokensOut,
		CacheReadTokens: model.CacheRead, CacheWriteTokens: model.CacheWrite,
		ToolCalls: model.ToolCalls, ToolErrors: model.ToolErrors,
		StatusCodes: nonEmpty(model.Statuses),
	}

	finishModelStat(&stat)
	return stat
}

func (aggregate bucketAggregate) setPercentiles(stat *ModelStat) {
	stat.TTFT = percentilesFromCounts(aggregate.TTFTBuckets, ttftEdges)
	stat.E2E = percentilesFromCounts(aggregate.E2EBuckets, e2eEdges)
	stat.Throughput = percentilesFromCounts(aggregate.ThroughputBuckets, tpsEdges)
}

func finishModelStat(stat *ModelStat) {
	stat.Uptime = ratio(stat.Successes, stat.Requests)
	stat.CacheRate = ratio(stat.CacheReadTokens, stat.InputTokens)
	stat.ToolErrorRate = ratio(stat.ToolErrors, stat.ToolCalls)
}

func retentionCutoff(now time.Time, days int) int64 {
	if days <= 0 {
		return 0
	}
	return now.Unix()/300 - int64(days)*24*12
}

// bucketAggregate folds retained buckets identically for summaries and series.
type bucketAggregate struct{ bucket }

func newBucketAggregate() bucketAggregate {
	return bucketAggregate{bucket: bucket{
		TTFTBuckets:       make([]uint64, len(ttftEdges)),
		E2EBuckets:        make([]uint64, len(e2eEdges)),
		ThroughputBuckets: make([]uint64, len(tpsEdges)),
	}}
}

func (a *bucketAggregate) add(b bucket) {
	a.Requests += b.Requests
	a.Successes += b.Successes
	a.TokensIn += b.TokensIn
	a.TokensOut += b.TokensOut
	a.CacheRead += b.CacheRead
	a.CacheWrite += b.CacheWrite
	a.ToolCalls += b.ToolCalls
	a.ToolErrors += b.ToolErrors
	addHistogram(a.TTFTBuckets, b.TTFTBuckets)
	addHistogram(a.E2EBuckets, b.E2EBuckets)
	addHistogram(a.ThroughputBuckets, b.ThroughputBuckets)
}

func addHistogram(dst, src []uint64) {
	for i := 0; i < len(dst) && i < len(src); i++ {
		dst[i] += src[i]
	}
}

// nonEmpty returns the map as-is when it holds entries, nil otherwise, so
// JSON payloads omit rather than show "{}" for healthy models.
func nonEmpty(m map[string]uint64) map[string]uint64 {
	if len(m) == 0 {
		return nil
	}
	return m
}

func sortModelStats(stats []ModelStat) {
	sort.Slice(stats, func(i, j int) bool {
		if stats[i].Backend != stats[j].Backend {
			return stats[i].Backend < stats[j].Backend
		}
		return stats[i].Model < stats[j].Model
	})
}
