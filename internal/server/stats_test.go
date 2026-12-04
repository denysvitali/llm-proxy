package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/denysvitali/llm-proxy/internal/backend"
	"github.com/denysvitali/llm-proxy/internal/config"
	"github.com/denysvitali/llm-proxy/internal/stats"
)

func TestSSEDataPayloads(t *testing.T) {
	data := "event: a\r\ndata: {\"x\":1}\r\n\r\ndata: {\"y\":\ndata: 2}\n\n: comment\n\n"
	got := sseDataPayloads([]byte(data))
	if len(got) != 2 {
		t.Fatalf("payloads = %q", got)
	}
	if string(got[0]) != `{"x":1}` {
		t.Fatalf("first payload = %q", got[0])
	}
	if string(got[1]) != "{\"y\":\n2}" {
		t.Fatalf("second payload = %q", got[1])
	}
}

func TestCountErroredToolResults(t *testing.T) {
	body := `{"model":"m","messages":[
		{"role":"user","content":"hi"},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","is_error":true},
			{"type":"tool_result","tool_use_id":"t2"},
			{"type":"text","text":"also saw an error"}]}]}`
	if n := countErroredToolResults([]byte(body), false); n != 1 {
		t.Fatalf("n = %d, want 1", n)
	}
	if n := countErroredToolResults([]byte(`{"messages":[{"role":"user","content":"plain"}]}`), false); n != 0 {
		t.Fatalf("string content counted: %d", n)
	}
}

// An agent loop replays its full history every turn; the same errored
// tool_result must be counted only on the turn it first appears (the turn
// whose last message carries it), not once per subsequent turn.
func TestCountErroredToolResultsLastMessageOnly(t *testing.T) {
	body := `{"model":"m","messages":[
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","is_error":true}]},
		{"role":"assistant","content":[{"type":"text","text":"retrying"}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","is_error":true},
			{"type":"tool_result","tool_use_id":"t2","is_error":true}]}]}`
	if n := countErroredToolResults([]byte(body), true); n != 2 {
		t.Fatalf("n = %d, want 2 (last message only)", n)
	}
	if n := countErroredToolResults([]byte(body), false); n != 3 {
		t.Fatalf("n = %d, want 3 (all messages)", n)
	}
}

// ---------------------------------------------------------------------------
// End-to-end through /v1/messages

// slowBodyReader widens the generation window so throughput lands above the
// recorder's minimum-meaningful-window threshold even in an in-process test.
type slowBodyReader struct {
	r   io.Reader
	dly time.Duration
}

func (b *slowBodyReader) Read(p []byte) (int, error) {
	time.Sleep(b.dly)
	return b.r.Read(p)
}

func TestStatsEndToEndAnthropicNative(t *testing.T) {
	streamBody := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"usage":{"input_tokens":20,"cache_read_input_tokens":10}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","content_block":{"type":"tool_use","id":"t"}}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","usage":{"output_tokens":5}}`,
		``,
	}, "\n")
	fb := &msgFakeBackend{
		supported:   map[backend.Kind]bool{backend.KindAnthropic: true},
		status:      http.StatusOK,
		contentType: "text/event-stream",
		body:        streamBody,
	}
	// slowNext makes exactly one later response body stream slowly so the
	// throughput observation clears the recorder's minimum window.
	wrapped := &slowOnceBackend{inner: fb}
	cfg := &config.Config{
		Backends:     []config.BackendConfig{{Type: "fake", APIKey: "k"}},
		Routes:       map[string]config.ModelRoute{"m1": {Backend: "fake", Model: "upstream-m1"}},
		DefaultRoute: config.ModelRoute{Backend: "fake"},
	}
	s := New(cfg, msgQuietLogger(), nil, []backend.Backend{wrapped})

	rec := postMsg(t, s, "/v1/messages", `{"model":"m1","max_tokens":10,"messages":[{"role":"user","content":"hello"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	// Client still received the stream byte-exact.
	for _, want := range []string{"message_start", `"tool_use"`, `"output_tokens":5`} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("client body missing %q: %s", want, rec.Body.String())
		}
	}

	// A follow-up request reports the tool result as errored; its response
	// body is delivered slowly so throughput gets recorded.
	fb.body = `{"content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":40}}`
	fb.contentType = "application/json"
	wrapped.slowNext = true
	postMsg(t, s, "/v1/messages", `{"model":"m1","max_tokens":10,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","is_error":true}]}]}`)

	rows := getStatsModels(t, s)
	if len(rows) != 1 {
		t.Fatalf("stats rows = %d, want 1: %+v", len(rows), rows)
	}
	row := rows[0]
	if row.Backend != "fake" || row.Model != "upstream-m1" {
		t.Fatalf("row identity = %s/%s", row.Backend, row.Model)
	}
	if row.Requests != 2 || row.Successes != 2 || row.Uptime != 1 {
		t.Fatalf("availability = %d/%d uptime %f", row.Successes, row.Requests, row.Uptime)
	}
	if row.InputTokens != 21 || row.OutputTokens != 45 || row.CacheReadTokens != 10 {
		t.Fatalf("tokens in/out/cache = %d/%d/%d", row.InputTokens, row.OutputTokens, row.CacheReadTokens)
	}
	if row.ToolCalls != 1 || row.ToolErrors != 1 || row.ToolErrorRate != 1 {
		t.Fatalf("tool calls/errors/rate = %d/%d/%f", row.ToolCalls, row.ToolErrors, row.ToolErrorRate)
	}
	if row.E2E.P50 <= 0 || row.E2E.P99 <= 0 || row.TTFT.P99 <= 0 {
		t.Fatalf("latencies missing: ttft %+v e2e %+v", row.TTFT, row.E2E)
	}
	if row.Throughput.P50 < 5 || row.Throughput.P50 > 700 {
		t.Fatalf("throughput p50 = %f outside sane band", row.Throughput.P50)
	}
}

// slowOnceBackend delivers one response's body at a crawl so measured
// generation windows clear the recorder's minimum in fast tests.
type slowOnceBackend struct {
	inner    *msgFakeBackend
	slowNext bool
}

var _ backend.Backend = (*slowOnceBackend)(nil)

func (b *slowOnceBackend) Name() string                                 { return b.inner.Name() }
func (b *slowOnceBackend) Models(ctx context.Context) ([]string, error) { return b.inner.Models(ctx) }
func (b *slowOnceBackend) Supports(k backend.Kind) bool                 { return b.inner.Supports(k) }

func (b *slowOnceBackend) Send(ctx context.Context, req *backend.Request) (*backend.Response, error) {
	resp, err := b.inner.Send(ctx, req)
	if err != nil || !b.slowNext {
		return resp, err
	}
	b.slowNext = false
	resp.Body = io.NopCloser(&slowBodyReader{r: resp.Body, dly: 60 * time.Millisecond})
	return resp, nil
}

func TestStatsRecordsUpstreamFailureAndTransportError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fb := &msgFakeBackend{
			supported: map[backend.Kind]bool{backend.KindAnthropic: true},
			status:    http.StatusBadGateway,
			body:      `{"error":{"message":"upstream down"}}`,
		}
		s := newMsgServer(t, fb, nil)
		postMsg(t, s, "/v1/messages", `{"model":"m1","max_tokens":10,"messages":[{"role":"user","content":"hello"}]}`)

		fb.sendErr = errFakeSend{}
		postMsg(t, s, "/v1/messages", `{"model":"m1","max_tokens":10,"messages":[{"role":"user","content":"hello"}]}`)

		rows := getStatsModels(t, s)
		row := rows[0]
		// Both requests fail transiently, so each records the full bounded retry
		// budget plus its final surfaced attempt. Retried attempts count as their
		// own upstream requests so the uptime denominator stays honest.
		if row.Requests != 2*(defaultRetryAttempts+1) || row.Successes != 0 || row.Uptime != 0 {
			t.Fatalf("availability = %d/%d uptime %f", row.Successes, row.Requests, row.Uptime)
		}
	})
}

type errFakeSend struct{}

func (errFakeSend) Error() string { return "boom" }

// getStatsModels issues GET /stats and decodes the models array.
func getStatsModels(t *testing.T, s *Server) []stats.ModelStat {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/stats", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/stats status = %d", rec.Code)
	}
	var parsed struct {
		Models []stats.ModelStat `json:"models"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("decode /stats: %v", err)
	}
	return parsed.Models
}

// ---------------------------------------------------------------------------
// Sniffer passthrough

func TestSnifferForwardsBytesAndCaptures(t *testing.T) {
	tr := newTracker(newTestStore(t, config.StatsConfig{}), "b", "m")
	payload := strings.Repeat("x", 4096)
	sn := newSniffer(io.NopCloser(strings.NewReader(payload)), tr, false, http.StatusOK)
	buf := make([]byte, len(payload)+16)
	total := 0
	for {
		n, err := sn.Read(buf[total:])
		total += n
		if err != nil {
			break
		}
	}
	if total != len(payload) || string(buf[:total]) != payload {
		t.Fatalf("passthrough broken: %d bytes", total)
	}
	sn.Finish()
	if tr.rep.Output != 0 {
		t.Fatalf("unexpected usage %+v", tr.rep)
	}
	_ = sn.Close()
	_ = sn.Close() // idempotent
}
