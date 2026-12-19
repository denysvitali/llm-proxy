package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/denysvitali/llm-proxy/internal/config"
	"github.com/denysvitali/llm-proxy/internal/shape"
	"github.com/denysvitali/llm-proxy/internal/stats"
)

// newTestStore builds a stats store on a private registry, closed with t.
func newTestStore(t *testing.T, cfg config.StatsConfig) *stats.Store {
	t.Helper()
	st := stats.New(stats.Options{Config: cfg, Registry: prometheus.NewRegistry(), Log: msgQuietLogger()})
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// recentRequests reads the store's request feed, failing t on error.
func recentRequests(t *testing.T, st *stats.Store) []stats.InspectedRequest {
	t.Helper()
	return mustFeed(t, st.RecentRequests)
}

// recentErrors reads the store's failure feed, failing t on error.
func recentErrors(t *testing.T, st *stats.Store) []stats.UpstreamErrorEvent {
	t.Helper()
	return mustFeed(t, st.RecentUpstreamErrors)
}

func mustFeed[T any](t *testing.T, read func(context.Context) ([]T, error)) []T {
	t.Helper()
	items, err := read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return items
}

func TestTrackerAttemptPhaseTransitions(t *testing.T) {
	st := newTestStore(t, config.StatsConfig{})
	tr := newTracker(st, "b", "m")
	if got := tr.phase(); got != attemptPending {
		t.Fatalf("new tracker phase = %v", got)
	}
	tr.noteFirstByte()
	first := tr.firstAt.Load()
	if got := tr.phase(); got != attemptFirstByte || first == 0 {
		t.Fatalf("after first byte phase = %v stamp = %d", got, first)
	}
	time.Sleep(time.Millisecond)
	tr.noteFirstByte()
	if tr.firstAt.Load() != first {
		t.Fatal("second byte moved the TTFT stamp")
	}
	tr.setUpstreamStatus(200)
	tr.done()
	if got := tr.phase(); got != attemptDone {
		t.Fatalf("after done phase = %v", got)
	}
	tr.done()
	if snap := st.Snapshot(); len(snap) != 1 || snap[0].Requests != 1 {
		t.Fatalf("done twice recorded %+v", snap)
	}
	if attemptPhase(9).String() != "attemptPhase(9)" || attemptDone.String() != "done" {
		t.Fatal("attemptPhase String")
	}
}

func TestTrackerDoneFromPending(t *testing.T) {
	tr := newTracker(newTestStore(t, config.StatsConfig{}), "b", "m")
	if tr.succeeded() {
		t.Fatal("transport error counted as success")
	}
	tr.done()
	if tr.phase() != attemptDone {
		t.Fatalf("phase = %v", tr.phase())
	}
	tr.noteFirstByte()
	if tr.phase() != attemptDone {
		t.Fatal("late first byte left the done state")
	}
}

type closeCounter struct {
	io.Reader
	closes int
}

func (c *closeCounter) Close() error { c.closes++; return nil }

func TestSnifferOverflowAndClose(t *testing.T) {
	tr := newTracker(newTestStore(t, config.StatsConfig{}), "b", "m")
	body := &closeCounter{Reader: strings.NewReader("x")}
	sn := newSniffer(body, tr, false, 200)
	sn.retain(make([]byte, sniffCap))
	if sn.state != sniffBuffering || sn.buf.Len() != sniffCap {
		t.Fatalf("at cap: state=%v len=%d", sn.state, sn.buf.Len())
	}
	if _, err := io.ReadAll(sn); err != nil {
		t.Fatal(err)
	}
	if sn.state != sniffOverflowed || sn.buf.Len() != 0 {
		t.Fatalf("past cap: state=%v len=%d", sn.state, sn.buf.Len())
	}
	sn.retain([]byte("y"))
	if sn.buf.Len() != 0 {
		t.Fatal("overflowed sniffer retained bytes")
	}
	_ = sn.Close()
	_ = sn.Close()
	if body.closes != 1 {
		t.Fatalf("closes = %d", body.closes)
	}
}

func TestSnifferVerdict(t *testing.T) {
	tr := newTracker(newTestStore(t, config.StatsConfig{}), "b", "m")
	cases := []struct {
		status int
		sse    bool
		body   string
		want   sniffVerdict
	}{
		{200, false, "", sniffNoBody},
		{0, false, `{}`, sniffFailed},
		{503, true, `data: {}`, sniffFailed},
		{200, true, `data: {"type":"error"}`, sniffStream},
		{200, false, `{"error":{"message":"quota"}}`, sniffErrorBody},
		{200, false, `{"id":"x"}`, sniffOK},
	}
	for _, tc := range cases {
		sn := newSniffer(io.NopCloser(strings.NewReader("")), tr, tc.sse, tc.status)
		if got := sn.verdict([]byte(tc.body)); got != tc.want {
			t.Errorf("status=%d sse=%v body=%q: verdict %v, want %v", tc.status, tc.sse, tc.body, got, tc.want)
		}
	}
	if sniffErrorBody.String() != "error-body" || sniffOverflowed.String() != "overflowed" {
		t.Fatal("sniff String")
	}
}

// statsAdapters returns one store per storage mode that summarizes locally
// recorded attempts: Prometheus (metrics-only), buckets (file), and Redis.
func statsAdapters(t *testing.T) map[string]*stats.Store {
	t.Helper()
	return map[string]*stats.Store{
		"Prometheus": newTestStore(t, config.StatsConfig{}),
		"memory":     newTestStore(t, config.StatsConfig{PersistFile: filepath.Join(t.TempDir(), "stats.json")}),
		"Redis":      newTestStore(t, config.StatsConfig{RedisURL: "redis://" + miniredis.RunT(t).Addr()}),
	}
}

func TestTrackerDoneRecordsBodyFailureOnce(t *testing.T) {
	for name, st := range statsAdapters(t) {
		tr := newTracker(st, "a", "m")
		tr.inspect("proxy-request", "anthropic")
		tr.setUpstreamStatus(200)
		tr.markBodyFailure()
		tr.noteUpstreamError([]byte(`{"error":{"message":"unavailable"}}`))
		tr.rep = stats.Usage{Input: 5, CacheWrite: 3}
		tr.noteFirstByte()
		tr.done()
		tr.done()

		rows := st.Snapshot()
		if len(rows) != 1 || rows[0].Requests != 1 || rows[0].Successes != 0 || rows[0].StatusCodes["200"] != 1 || rows[0].CacheWriteTokens != 3 {
			t.Fatalf("%s completion recorded incorrectly: %+v", name, rows)
		}
		if rows[0].TTFT != (stats.Percentiles{}) || rows[0].E2E != (stats.Percentiles{}) {
			t.Fatalf("%s body failure recorded latency observations: %+v", name, rows[0])
		}
		requests, errors := recentRequests(t, st), recentErrors(t, st)
		if len(requests) != 1 || len(errors) != 1 || errors[0].RequestID != requests[0].ID ||
			!errors[0].At.Equal(requests[0].At) || errors[0].Message != "unavailable" {
			t.Fatalf("%s completion activity differs: requests=%+v errors=%+v", name, requests, errors)
		}
	}
}

// An upstream error body has a first byte, but it is not generation latency:
// a fast 429 must not record a near-zero TTFT for the failing backend.
func TestTrackerErrorStatusRecordsNoLatency(t *testing.T) {
	st := newTestStore(t, config.StatsConfig{})
	tr := newTracker(st, "a", "m")
	tr.setUpstreamStatus(429)
	tr.noteFirstByte()
	tr.done()
	rows := st.Snapshot()
	if len(rows) != 1 || rows[0].StatusCodes["429"] != 1 {
		t.Fatalf("rows = %+v", rows)
	}
	if rows[0].TTFT != (stats.Percentiles{}) || rows[0].E2E != (stats.Percentiles{}) {
		t.Fatalf("error status recorded latency: %+v", rows[0])
	}
}

// Shapes travel with a request's inspection record into the shared feed, so
// every replica answers /api/shapes/{id} with the same trees.
func TestSharedStatsCarryShapeTraces(t *testing.T) {
	cfg := config.StatsConfig{RedisURL: "redis://" + miniredis.RunT(t).Addr(), RedisKeyPrefix: "fleet:"}
	writer, reader := newTestStore(t, cfg), newTestStore(t, cfg)
	tr := newTracker(writer, "provider", "model")
	tr.inspect("proxy-shapes", "chat")
	tr.noteClientRequest(shape.Infer([]byte(`{"model":"alias","messages":[]}`)))
	tr.noteUpstreamRequest(shape.Infer([]byte(`{"model":"upstream","messages":[],"max_tokens":16}`)))
	tr.setUpstreamStatus(http.StatusOK)
	tr.done()
	if tr.request.Shapes == nil || tr.request.Shapes.RequestChanges == nil {
		t.Fatalf("local trace = %+v", tr.request.Shapes)
	}
	detail, ok, err := reader.Request(context.Background(), tr.request.ID)
	if err != nil || !ok {
		t.Fatalf("shared request: ok=%v err=%v", ok, err)
	}
	if detail.Shapes == nil || detail.Shapes.RequestChanges == nil || detail.Shapes.RequestChanges.Identical {
		t.Fatalf("shared trace = %+v", detail.Shapes)
	}
	rec := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/api/shapes/"+tr.request.ID, nil)
	request.SetPathValue("id", tr.request.ID)
	(&Server{stats: reader}).handleShape(rec, request)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"request_upstream"`) {
		t.Fatalf("shared shape detail: %d %s", rec.Code, rec.Body.String())
	}
}

// The activity handlers serve empty feeds as arrays, and answer 503 rather
// than local data when shared history is configured but unusable.
func TestActivityHandlersEmptyAndUnavailable(t *testing.T) {
	serve := func(st *stats.Store, path string) *httptest.ResponseRecorder {
		s := &Server{stats: st}
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, path, nil)
		switch path {
		case "/api/stats/errors":
			s.handleStatsErrors(w, r)
		case "/api/requests":
			s.handleRequests(w, r)
		default:
			r.SetPathValue("id", "missing")
			s.handleRequest(w, r)
		}
		return w
	}
	local := newTestStore(t, config.StatsConfig{})
	for path, want := range map[string]string{"/api/stats/errors": `{"errors":[]}`, "/api/requests": `{"requests":[]}`} {
		if w := serve(local, path); w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != want {
			t.Fatalf("empty %s: status=%d body=%s", path, w.Code, w.Body.String())
		}
	}
	if w := serve(local, "/api/requests/missing"); w.Code != http.StatusNotFound {
		t.Fatalf("missing request: status=%d", w.Code)
	}
	failed := newTestStore(t, config.StatsConfig{RedisURL: "invalid://host"})
	for _, path := range []string{"/api/stats/errors", "/api/requests", "/api/requests/missing"} {
		if w := serve(failed, path); w.Code != http.StatusServiceUnavailable {
			t.Fatalf("failed shared %s: status=%d body=%s", path, w.Code, w.Body.String())
		}
	}
}

func TestTrackerReleasesRetryBodiesAndMergesUsage(t *testing.T) {
	tr := newTracker(newTestStore(t, config.StatsConfig{}), "b", "m")
	for i, data := range []string{
		`{"usage":{"input_tokens":12,"output_tokens":1}}`,
		`{"usage":{"input_tokens":10,"output_tokens":3}}`,
	} {
		body := &closeCounter{Reader: strings.NewReader(data)}
		resp := jsonResponse(http.StatusOK, "")
		resp.Body = body
		tr.observeResponse(resp, false)
		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			_ = resp.Body.Close()
			tr.finishResponse()
		} else {
			tr.done()
		}
		if tr.response != nil || body.closes != 1 {
			t.Fatalf("body %d still held or closed %d times", i, body.closes)
		}
	}
	if tr.rep.Input != 12 || tr.rep.Output != 3 {
		t.Fatalf("usage = %+v, want per-field maxima", tr.rep)
	}
}
