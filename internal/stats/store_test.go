package stats

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"google.golang.org/protobuf/proto"

	"github.com/denysvitali/llm-proxy/internal/config"
)

func TestStatsStorageParity(t *testing.T) {
	mini := miniredis.RunT(t)
	local := newStore(prometheus.NewRegistry(), config.StatsConfig{
		PersistFile: filepath.Join(t.TempDir(), "stats.json"), RetentionDays: 1,
	}, nil)
	shared := newStore(prometheus.NewRegistry(), config.StatsConfig{
		RedisURL: "redis://" + mini.Addr(), RetentionDays: 1,
	}, nil)
	t.Cleanup(func() { _ = local.Close(); _ = shared.Close() })
	now := time.Now().UTC()
	attempts := []Attempt{
		{At: now.Add(-48 * time.Hour), Backend: "a", Model: "m", Status: "503", TTFT: 50, E2E: 55},
		{At: now, Backend: "a", Model: "m", Status: "200", Success: true, TTFT: 0.1, E2E: 1, Throughput: 30,
			Usage: Usage{Input: 100, Output: 30, CacheRead: 20, CacheWrite: 7, ToolCalls: 2}},
		{At: now.Add(-10 * time.Minute), Backend: "a", Model: "m", Status: "429", TTFT: 0.2, E2E: 0.5},
		{At: now, Backend: "a", Model: "m", Status: StatusError, Message: "connection failed"},
		{At: now, Backend: "a", Model: "m", Status: "200", Message: "error in success body"},
		{At: now, Backend: "b", Model: "other", Status: "201", Success: true,
			Usage: Usage{Input: 20, Output: 5, CacheWrite: 3}},
	}
	for _, attempt := range attempts {
		local.RecordAttempt(attempt)
		shared.RecordAttempt(attempt)
	}
	local.RecordToolErrors("a", "m", 1)
	shared.RecordToolErrors("a", "m", 1)

	want := local.Snapshot()
	if len(want) != 2 || want[0].Requests != 5 || want[0].Successes != 1 || want[0].CacheWriteTokens != 7 || want[0].ToolErrors != 1 {
		t.Fatalf("local totals = %+v", want)
	}
	if expected := map[string]uint64{"503": 1, "429": 1, "error": 1, "200": 1}; !reflect.DeepEqual(want[0].StatusCodes, expected) {
		t.Fatalf("failure statuses = %v, want %v", want[0].StatusCodes, expected)
	}
	if got := shared.Snapshot(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Redis summary = %+v, memory summary = %+v", got, want)
	}
	redisModels, err := shared.redis.loadModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for name, model := range redisModels {
		localModel := local.snapshotForPersist().Models[name]
		redisBuckets := make(map[time.Time]bucket, len(model.Buckets))
		for _, b := range model.Buckets {
			redisBuckets[b.WindowStart] = b
		}
		for _, wantBucket := range localModel.Buckets {
			gotBucket := redisBuckets[wantBucket.WindowStart]
			wantJSON, err := json.Marshal(wantBucket)
			if err != nil {
				t.Fatal(err)
			}
			gotJSON, err := json.Marshal(gotBucket)
			if err != nil {
				t.Fatal(err)
			}
			if string(gotJSON) != string(wantJSON) {
				t.Fatalf("bucket %s differs: Redis=%s memory=%s", wantBucket.WindowStart, gotJSON, wantJSON)
			}
		}
	}
	// Prometheus keeps its established histogram boundaries and process-local
	// observations. The counters and derived rates must agree across adapters.
	if got := withoutPercentiles(shared.snapshotFromPrometheus()); !reflect.DeepEqual(got, withoutPercentiles(want)) {
		t.Fatalf("Prometheus counters = %+v, storage counters = %+v", got, withoutPercentiles(want))
	}
	for _, scope := range [][2]string{{"", ""}, {"a", ""}, {"a", "m"}, {"b", "other"}, {"missing", ""}} {
		for _, rng := range []string{"1h", "6h", "24h", "7d"} {
			wantSeries, err := local.SeriesFor(rng, now, scope[0], scope[1])
			if err != nil {
				t.Fatal(err)
			}
			got, err := shared.SeriesFor(rng, now, scope[0], scope[1])
			if err != nil || !reflect.DeepEqual(got, wantSeries) {
				t.Fatalf("%s scope %v differs: Redis=%+v memory=%+v err=%v", rng, scope, got, wantSeries, err)
			}
		}
	}

	local.persist()
	reloaded := newStore(prometheus.NewRegistry(), local.cfg, nil)
	t.Cleanup(func() { _ = reloaded.Close() })
	if err := reloaded.load(local.cfg.PersistFile); err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Snapshot(); !reflect.DeepEqual(got, want) {
		t.Fatalf("JSON round trip = %+v, want %+v", got, want)
	}
	if got := reloaded.snapshotFromPrometheus(); len(got) != 0 {
		t.Fatalf("restored history leaked into process-local metrics: %+v", got)
	}
	saved := reloaded.snapshotForPersist().Models["a\x00m"]
	if len(saved.Buckets) != 2 || saved.Buckets[1].CacheWrite != 7 || saved.Statuses["503"] != 1 {
		t.Fatalf("retention or persisted cache-write/status totals lost: %+v", saved)
	}

	// An unavailable Redis still falls back to this instance's metrics/series.
	if err := shared.redis.client.Close(); err != nil {
		t.Fatal(err)
	}
	if got := withoutPercentiles(shared.Snapshot()); !reflect.DeepEqual(got, withoutPercentiles(want)) {
		t.Fatalf("Redis fallback counters = %+v, want %+v", got, withoutPercentiles(want))
	}
	wantSeries, _, _ := local.Series("1h", now)
	if got, _, err := shared.Series("1h", now); err != nil || !reflect.DeepEqual(got, wantSeries) {
		t.Fatalf("Redis fallback series differs: err=%v", err)
	}
}

func withoutPercentiles(rows []ModelStat) []ModelStat {
	out := append([]ModelStat(nil), rows...)
	for i := range out {
		out[i].TTFT, out[i].E2E, out[i].Throughput = Percentiles{}, Percentiles{}, Percentiles{}
	}
	return out
}

func TestStatsSnapshotIsDetached(t *testing.T) {
	st := newStore(prometheus.NewRegistry(), config.StatsConfig{}, nil)
	a := Attempt{At: time.Now(), Backend: "a", Model: "m", Status: "503", TTFT: 0.2, E2E: 0.4, Throughput: 5,
		Usage: Usage{Input: 10, Output: 2, CacheWrite: 3}}
	st.RecordAttempt(a)
	snapshot := st.snapshotForPersist()
	before, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	st.RecordAttempt(a)
	after, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatal("recording another attempt mutated a detached snapshot")
	}
	model := snapshot.Models["a\x00m"]
	model.Buckets[0].StatusCodes["503"] = 100
	model.Buckets[0].TTFTBuckets[histIndex(ttftEdges, a.TTFT)] = 100
	model.Buckets[0].E2EBuckets[histIndex(e2eEdges, a.E2E)] = 100
	model.Buckets[0].ThroughputBuckets[histIndex(tpsEdges, a.Throughput)] = 100
	model.Statuses["503"] = 100
	fresh := st.snapshotForPersist().Models["a\x00m"]
	if fresh.Statuses["503"] != 2 || fresh.Buckets[0].StatusCodes["503"] != 2 ||
		fresh.Buckets[0].TTFTBuckets[histIndex(ttftEdges, a.TTFT)] != 2 ||
		fresh.Buckets[0].E2EBuckets[histIndex(e2eEdges, a.E2E)] != 2 ||
		fresh.Buckets[0].ThroughputBuckets[histIndex(tpsEdges, a.Throughput)] != 2 {
		t.Fatal("snapshot map/histogram mutation changed live stats")
	}
}

func TestStatsLegacyPersistenceRetainsCounters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.json")
	old := time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339)
	// Original v1 files may omit cache_write and model-level status_codes.
	legacy := fmt.Sprintf(`{"version":1,"models":{"a\u0000m":{"requests":1,"tokens_in":10,"buckets":[{"window_start":%q,"requests":1,"status_codes":{"503":1}}]}}}`, old)
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newStore(prometheus.NewRegistry(), config.StatsConfig{PersistFile: path, RetentionDays: 1}, nil)
	if err := st.load(path); err != nil {
		t.Fatal(err)
	}
	st.RecordAttempt(Attempt{At: time.Now(), Backend: "a", Model: "m", Status: "200", Success: true,
		Usage: Usage{CacheWrite: 4}})
	rows := st.Snapshot()
	if len(rows) != 1 || rows[0].Requests != 2 || rows[0].InputTokens != 10 || rows[0].CacheWriteTokens != 4 || rows[0].StatusCodes["503"] != 1 {
		t.Fatalf("legacy counters = %+v", rows)
	}
	if buckets := st.snapshotForPersist().Models["a\x00m"].Buckets; len(buckets) != 1 {
		t.Fatalf("expired legacy buckets retained: %+v", buckets)
	}
}

func TestStatsConcurrentSnapshotsAndRecording(t *testing.T) {
	st := newStore(prometheus.NewRegistry(), config.StatsConfig{RetentionDays: 1}, nil)
	a := Attempt{At: time.Now().Add(-48 * time.Hour), Backend: "a", Model: "m", Status: "503", TTFT: 0.2}
	st.RecordAttempt(a)
	a.At = time.Now()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 100 {
				st.RecordAttempt(a)
			}
		})
	}
	for range 4 {
		wg.Go(func() {
			for range 100 {
				if _, err := json.Marshal(st.snapshotForPersist()); err != nil {
					t.Error(err)
				}
				st.snapshotFromBuckets()
				st.Snapshot()
				if _, _, err := st.Series("1h", a.At); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	row := st.snapshotFromBuckets()[0]
	if row.Requests != 401 || row.StatusCodes["503"] != 401 {
		t.Fatalf("concurrent counters = %+v", row)
	}
	if buckets := st.snapshotForPersist().Models["a\x00m"].Buckets; len(buckets) != 1 || buckets[0].Requests != 400 {
		t.Fatalf("retention buckets = %+v", buckets)
	}
}

// A failed attempt (here an HTTP 200 carrying an error body) reaches every
// adapter and both activity feeds with the same identity and timestamp.
func TestStatsFailedAttemptReachesEveryAdapter(t *testing.T) {
	mini := miniredis.RunT(t)
	st := newStore(prometheus.NewRegistry(), config.StatsConfig{RedisURL: "redis://" + mini.Addr()}, nil)
	t.Cleanup(func() { _ = st.Close() })
	st.RecordAttempt(Attempt{
		At: time.Now(), Backend: "a", Model: "m", Status: "200", Message: "unavailable",
		Usage:   Usage{Input: 5, CacheWrite: 3},
		Request: InspectedRequest{ID: "request-id", ProxyRequestID: "proxy-request", Backend: "a", Model: "m", Kind: "anthropic"},
	})

	for name, rows := range map[string][]ModelStat{
		"Redis": st.Snapshot(), "memory": st.snapshotFromBuckets(), "Prometheus": st.snapshotFromPrometheus(),
	} {
		if len(rows) != 1 || rows[0].Requests != 1 || rows[0].Successes != 0 || rows[0].StatusCodes["200"] != 1 || rows[0].CacheWriteTokens != 3 {
			t.Fatalf("%s completion recorded incorrectly: %+v", name, rows)
		}
	}
	requests, errors := st.localRequests(), st.localUpstreamErrors()
	if len(requests) != 1 || len(errors) != 1 || errors[0].RequestID != requests[0].ID || !errors[0].At.Equal(requests[0].At) {
		t.Fatalf("completion activity differs: requests=%+v errors=%+v", requests, errors)
	}
	if requests[0].Status != "200" || requests[0].Error != "unavailable" {
		t.Fatalf("inspection not stamped with the outcome: %+v", requests[0])
	}
}

func TestSnapshotWithPersistenceCountsEachRequestOnce(t *testing.T) {
	reg := prometheus.NewRegistry()
	st := newStore(reg, config.StatsConfig{PersistFile: filepath.Join(t.TempDir(), "stats.json")}, nil)
	defer func() { _ = st.Close() }()

	// One successful and one failed attempt against the same backend/model.
	recordStatus(st, "fake", "upstream-m1", "200", Usage{})
	recordStatus(st, "fake", "upstream-m1", "503", Usage{})

	for _, row := range st.Snapshot() {
		if row.Backend != "fake" || row.Model != "upstream-m1" {
			continue
		}
		// RecordAttempt folds each attempt into both the lifetime counters and the
		// current 5-minute bucket; the summary must not sum the two.
		if row.Requests != 2 || row.Successes != 1 {
			t.Fatalf("requests = %d, successes = %d; want 1 success in 2 requests (no double count)", row.Requests, row.Successes)
		}
		return
	}
	t.Fatal("snapshot missing fake/upstream-m1 row")
}

func TestStatsSeriesRecordsWithoutPersistence(t *testing.T) {
	reg := prometheus.NewRegistry()
	st := newStore(reg, config.StatsConfig{}, nil)
	recordStatus(st, "fake", "upstream-m1", "200", Usage{})

	now := time.Now()
	series, models, err := st.Series("1h", now)
	if err != nil {
		t.Fatalf("Series: %v", err)
	}
	var requests uint64
	for _, point := range series.Requests {
		requests += uint64(point.Value)
	}
	if requests == 0 {
		t.Fatalf("requests series = %#v, want recorded traffic", series.Requests)
	}
	if len(models) != 1 || models[0] != "upstream-m1" {
		t.Fatalf("models = %#v, want [upstream-m1]", models)
	}
}

func TestStatsSeriesScopeIncludesLoadedModels(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.json")
	now := time.Now()
	window := now.Truncate(5 * time.Minute)
	snapshot := statsSnapshot{
		Version: 1,
		SavedAt: now,
		Models: map[string]modelSnapshot{
			"fake\x00loaded-model": {
				Buckets: []bucket{{
					WindowStart:       window,
					Requests:          2,
					Successes:         1,
					TokensIn:          10,
					TokensOut:         5,
					TTFTBuckets:       make([]uint64, len(ttftEdges)),
					E2EBuckets:        make([]uint64, len(e2eEdges)),
					ThroughputBuckets: make([]uint64, len(tpsEdges)),
				}},
			},
		},
	}
	data, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write snapshot: %v", err)
	}

	reg := prometheus.NewRegistry()
	st := newStore(reg, config.StatsConfig{
		PersistFile:   path,
		RetentionDays: 7,
	}, nil)
	if err := st.load(path); err != nil {
		t.Fatalf("load: %v", err)
	}

	result, models, err := st.Series("1h", now)
	if err != nil {
		t.Fatalf("Series: %v", err)
	}
	var requests float64
	for _, point := range result.Requests {
		requests += point.Value
	}
	if requests != 2 {
		t.Fatalf("requests = %f, want 2", requests)
	}
	if len(models) != 1 || models[0] != "loaded-model" {
		t.Fatalf("models = %#v, want [loaded-model]", models)
	}
}

func histFromBuckets(bounds []float64, counts []uint64) *dto.Histogram {
	h := &dto.Histogram{SampleCount: proto.Uint64(counts[len(counts)-1])}
	for i := range bounds {
		h.Bucket = append(h.Bucket, &dto.Bucket{
			CumulativeCount: proto.Uint64(counts[i]),
			UpperBound:      proto.Float64(bounds[i]),
		})
	}
	return h
}

func TestBucketQuantile(t *testing.T) {
	h := histFromBuckets(
		[]float64{0.1, 0.5, 1, 2.5, math.Inf(1)},
		[]uint64{2, 5, 8, 10, 14},
	)
	// rank 7 of 14 falls in bucket (0.5, 1]: interpolated inside it.
	if q := bucketQuantile(0.5, h); q <= 0.5 || q > 1 {
		t.Fatalf("p50 = %f outside its bucket", q)
	}
	// rank 13.86 falls in the final finite bucket (1, 2.5].
	if p99 := bucketQuantile(0.99, h); p99 <= 1 || p99 > 2.5 {
		t.Fatalf("p99 = %f outside its bucket", p99)
	}
	// A full-rank query against an infinite top bucket degrades to its lower edge.
	if got := bucketQuantile(1, h); got != 2.5 {
		t.Fatalf("q=1 with +Inf top bucket = %f, want 2.5", got)
	}
}

func TestPercentilesOfEmpty(t *testing.T) {
	if got := percentilesOf(nil); got != (Percentiles{}) {
		t.Fatalf("nil histogram gave %+v", got)
	}
}

func TestCacheRateComputation(t *testing.T) {
	reg := prometheus.NewRegistry()
	st := newStore(reg, config.StatsConfig{}, nil)

	// input=100, cached=40 -> 0.4. Upstream providers report input_tokens
	// inclusive of cached tokens, so cache_read is a subset of input, not
	// additive with it.
	recordStatus(st, "b", "m", StatusError, Usage{Input: 100, CacheRead: 40})

	// input=0 -> ratio guards division by zero and yields 0.
	recordStatus(st, "b", "m2", StatusError, Usage{})

	// Regression for the live-dashboard numbers: 98,112 cached of 98,479
	// input -> 99.6%, not 49.9%.
	recordStatus(st, "b", "m3", StatusError, Usage{Input: 98479, CacheRead: 98112})

	got := st.Snapshot()
	if len(got) != 3 {
		t.Fatalf("snapshot rows = %d, want 3: %+v", len(got), got)
	}
	byModel := make(map[string]ModelStat, len(got))
	for _, r := range got {
		byModel[r.Model] = r
	}

	if want := 40.0 / 100.0; byModel["m"].CacheRate != want {
		t.Fatalf("m CacheRate = %f, want %f", byModel["m"].CacheRate, want)
	}
	if byModel["m2"].CacheRate != 0 {
		t.Fatalf("m2 CacheRate = %f, want 0", byModel["m2"].CacheRate)
	}
	if want := 98112.0 / 98479.0; byModel["m3"].CacheRate != want {
		t.Fatalf("m3 CacheRate = %f, want %f", byModel["m3"].CacheRate, want)
	}
}

func TestRecentRingOrderAndCap(t *testing.T) {
	st := newStore(prometheus.NewRegistry(), config.StatsConfig{}, nil)
	for i := 0; i < maxRecentErrors+10; i++ {
		recordStatus(st, "b", "m", "503", Usage{})
	}
	recent := st.localUpstreamErrors()
	if len(recent) != maxRecentErrors {
		t.Fatalf("len(recent) = %d, want %d", len(recent), maxRecentErrors)
	}
	// Newest first: all entries are identical here, so verify count stays at cap.
	if recent[0].Status != "503" {
		t.Fatalf("status = %s", recent[0].Status)
	}
}

// recordStatus records one attempt now; 2xx statuses count as successes.
func recordStatus(st *Store, backend, model, status string, usage Usage) {
	st.RecordAttempt(Attempt{
		At: time.Now(), Backend: backend, Model: model, Status: status,
		Success: strings.HasPrefix(status, "2"), Usage: usage,
	})
}

// Independent parity check against a full scrape of the registered vectors.
func (st *Store) snapshotFromPrometheus() []ModelStat {
	type row struct {
		stat               ModelStat
		ttft, e2e, through *dto.Histogram
		body200Failures    uint64 // 2xx replies whose body was an error object
	}
	rows := map[string]*row{}

	get := func(backendName, model string) *row {
		key := backendName + "\x00" + model
		r, ok := rows[key]
		if !ok {
			r = &row{}
			r.stat.Backend = backendName
			r.stat.Model = model
			rows[key] = r
		}
		return r
	}

	collectInto := func(vec *prometheus.MetricVec, fn func(labels []string, m *dto.Metric)) {
		ch := make(chan prometheus.Metric, 64)
		go func() {
			vec.Collect(ch)
			close(ch)
		}()
		for m := range ch {
			dm := &dto.Metric{}
			if m.Write(dm) != nil || len(dm.Label) < 2 {
				continue
			}
			labels := make([]string, len(dm.Label))
			for i, l := range dm.Label {
				labels[i] = l.GetValue()
			}
			fn(labels, dm)
		}
	}

	collectInto(st.requests.MetricVec, func(labels []string, m *dto.Metric) {
		v := m.GetCounter().GetValue()
		r := get(labels[0], labels[1])
		r.stat.Requests += uint64(v)
		if strings.HasPrefix(labels[2], "2") {
			r.stat.Successes += uint64(v)
		}
	})
	collectInto(st.tokens.MetricVec, func(labels []string, m *dto.Metric) {
		v := uint64(m.GetCounter().GetValue())
		r := get(labels[0], labels[1])
		switch labels[2] {
		case tokenInput:
			r.stat.InputTokens += v
		case tokenOutput:
			r.stat.OutputTokens += v
		case tokenCacheRead:
			r.stat.CacheReadTokens += v
		case tokenCacheWrit:
			r.stat.CacheWriteTokens += v
		}
	})
	collectInto(st.calls.MetricVec, func(labels []string, m *dto.Metric) {
		get(labels[0], labels[1]).stat.ToolCalls += uint64(m.GetCounter().GetValue())
	})
	collectInto(st.errs.MetricVec, func(labels []string, m *dto.Metric) {
		get(labels[0], labels[1]).stat.ToolErrors += uint64(m.GetCounter().GetValue())
	})
	collectInto(st.statuses.MetricVec, func(labels []string, m *dto.Metric) {
		v := uint64(m.GetCounter().GetValue())
		r := get(labels[0], labels[1])
		if strings.HasPrefix(labels[2], "2") {
			// Body-failures (HTTP 200 carrying an error object) were recorded
			// under the same status label as real successes; net them out of
			// the successes count so uptime stays honest.
			r.body200Failures += v
		}
		if r.stat.StatusCodes == nil {
			r.stat.StatusCodes = map[string]uint64{}
		}
		r.stat.StatusCodes[labels[2]] += uint64(m.GetCounter().GetValue())
	})
	hist := func(vec *prometheus.HistogramVec, dst func(*row) **dto.Histogram) {
		collectInto(vec.MetricVec, func(labels []string, m *dto.Metric) {
			if hm := m.GetHistogram(); hm != nil {
				p := dst(get(labels[0], labels[1]))
				*p = hm
			}
		})
	}
	hist(st.ttft, func(r *row) **dto.Histogram { return &r.ttft })
	hist(st.e2e, func(r *row) **dto.Histogram { return &r.e2e })
	hist(st.through, func(r *row) **dto.Histogram { return &r.through })

	out := make([]ModelStat, 0, len(rows))
	for _, r := range rows {
		s := r.stat
		if s.Successes >= r.body200Failures {
			s.Successes -= r.body200Failures
		} else {
			s.Successes = 0
		}
		s.TTFT = percentilesOf(r.ttft)
		s.E2E = percentilesOf(r.e2e)
		s.Throughput = percentilesOf(r.through)
		finishModelStat(&s)
		out = append(out, s)
	}
	sortModelStats(out)
	return out
}

func TestLocalSnapshotRefresh(t *testing.T) {
	st := newStore(prometheus.NewRegistry(), config.StatsConfig{}, nil)
	now := time.Now()
	for _, status := range []string{"503", "200"} {
		st.RecordAttempt(Attempt{At: now, Backend: "a", Model: "m", Status: status, Success: status == "200", TTFT: .2, E2E: 1, Throughput: 50})
		got := st.Snapshot()
		if want := st.snapshotFromPrometheus(); !reflect.DeepEqual(got, want) {
			t.Fatalf("local %+v, metrics %+v", got, want)
		}
		got[0].StatusCodes["503"] = 42
		got[0].Requests = 42
		if st.Snapshot()[0].StatusCodes["503"] != 1 || st.Snapshot()[0].Requests == 42 {
			t.Fatal("caller modified a cached row")
		}
	}
	st.RecordToolErrors("a", "m", 2)
	st.RecordToolErrors("a", "another", 1)
	if got := st.Snapshot(); !reflect.DeepEqual(got, st.snapshotFromPrometheus()) {
		t.Fatalf("stale after tool errors: %+v", got)
	}
	win := now.Unix() / 300
	if st.localSnapshot(win)[1].TTFT.P50 == 0 || st.localSnapshot(win + 1)[1].TTFT.P50 != 0 {
		t.Fatal("latency retention did not advance")
	}
}

func TestSeriesRetainedOutsideQuery(t *testing.T) {
	st := newStore(prometheus.NewRegistry(), config.StatsConfig{RetentionDays: 7}, nil)
	now := time.Now()
	for i := range 50 {
		st.RecordAttempt(Attempt{At: now.Add(-24*time.Hour + time.Duration(i)*5*time.Minute), Backend: "a", Model: "m", Status: "200", Success: true})
	}
	series, models, err := st.Series("1h", now)
	if err != nil || !reflect.DeepEqual(models, []string{"m"}) {
		t.Fatalf("models=%v err=%v", models, err)
	}
	for _, point := range series.Requests {
		if point.Value != 0 {
			t.Fatal("counted out-of-range request")
		}
	}
}
