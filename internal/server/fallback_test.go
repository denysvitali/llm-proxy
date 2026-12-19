package server

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/denysvitali/llm-proxy/internal/backend"
	"github.com/denysvitali/llm-proxy/internal/config"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// newNamedScripted builds a scriptedBackend under a different name so
// fallback chains can address several fakes in one server.
func newNamedScripted(name string, kind backend.Kind, steps ...step) *scriptedBackend {
	b := newScripted(kind, steps...)
	b.name = name
	return b
}

// newFallbackServer wires a two-backend chain: "fake" is primary for m1,
// "second" is its fallback. Backend-level fallbacks are appended separately
// by the tests that exercise them.
func newFallbackServer(t *testing.T, primary, secondary backend.Backend, primaryCfg config.BackendConfig, routes map[string]config.ModelRoute) *Server {
	t.Helper()
	cfg := &config.Config{
		Backends: []config.BackendConfig{primaryCfg, {Type: "second", APIKey: "k"}},
		Routes:   routes,
	}
	return New(cfg, msgQuietLogger(), nil, []backend.Backend{primary, secondary})
}

func fallbackRoute() map[string]config.ModelRoute {
	return map[string]config.ModelRoute{
		"m1": {
			Backend:   "fake",
			Model:     "upstream-m1",
			Fallbacks: []config.FallbackRoute{{Backend: "second", Model: "upstream-m1"}},
		},
	}
}

// TestFallbackServesWhenPrimaryExhausted: the primary answers nothing but
// retryable 503s, so after its retry budget is spent the request moves to
// the fallback, which serves a full stream. The client only ever sees the
// fallback's answer.
func TestFallbackServesWhenPrimaryExhausted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		primary := newNamedScripted("fake", backend.KindOpenAIChat,
			step{resp: unavailableResponse(http.StatusServiceUnavailable, `{"error":{"message":"down"}}`)})
		secondary := newNamedScripted("second", backend.KindOpenAIChat,
			step{resp: sseResponse("text/event-stream", fullChatSSE)})
		s := newFallbackServer(t, primary, secondary,
			config.BackendConfig{Type: "fake", APIKey: "k"}, fallbackRoute())

		rec := postMsg(t, s, "/v1/messages", anthropicStreamRequest)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "event: message_stop") {
			t.Fatalf("fallback stream incomplete:\n%s", rec.Body.String())
		}
		if got := testutil.ToFloat64(s.metrics.fallbacks.WithLabelValues("fake", "second")); got != 1 {
			t.Fatalf("fallback metric = %v, want 1", got)
		}
	})
}

// TestFallbackAfter5xxRetries: a transient 500 spends the connect-phase retry
// budget in place, and only then moves the request to the fallback — still
// before anything has reached the client.
func TestFallbackAfter5xxRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		primary := newNamedScripted("fake", backend.KindOpenAIChat,
			step{resp: unavailableResponse(http.StatusInternalServerError, `{"error":{"message":"boom"}}`)})
		secondary := newNamedScripted("second", backend.KindOpenAIChat,
			step{resp: sseResponse("text/event-stream", fullChatSSE)})
		s := newFallbackServer(t, primary, secondary,
			config.BackendConfig{Type: "fake", APIKey: "k"}, fallbackRoute())

		rec := postMsg(t, s, "/v1/messages", anthropicStreamRequest)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if primary.callCount() != defaultRetryAttempts+1 {
			t.Fatalf("primary attempts = %d, want %d (1 + defaultRetryAttempts)", primary.callCount(), defaultRetryAttempts+1)
		}
	})
}

// TestNoFallbackOnClientError: a 400 rejection is relayed verbatim; the
// fallback never sees the request.
func TestNoFallbackOnClientError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		primary := newNamedScripted("fake", backend.KindOpenAIChat,
			step{resp: unavailableResponse(http.StatusBadRequest, `{"error":{"message":"bad input"}}`)})
		secondary := newNamedScripted("second", backend.KindOpenAIChat,
			step{resp: sseResponse("text/event-stream", fullChatSSE)})
		s := newFallbackServer(t, primary, secondary,
			config.BackendConfig{Type: "fake", APIKey: "k"}, fallbackRoute())

		rec := postMsg(t, s, "/v1/messages", `{"model":"m1","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 relayed", rec.Code)
		}
		if secondary.callCount() != 0 {
			t.Fatalf("fallback attempts = %d, want 0", secondary.callCount())
		}
	})
}

// TestNoFallbackAfterContentFlowed: once the primary streamed content and
// broke, replaying on the fallback would duplicate output, so the break is
// surfaced in-band instead.
func TestNoFallbackAfterContentFlowed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		primary := newNamedScripted("fake", backend.KindOpenAIChat,
			step{resp: sseResponse("text/event-stream", brokenChatSSE)})
		secondary := newNamedScripted("second", backend.KindOpenAIChat,
			step{resp: sseResponse("text/event-stream", fullChatSSE)})
		s := newFallbackServer(t, primary, secondary,
			config.BackendConfig{Type: "fake", APIKey: "k"}, fallbackRoute())

		rec := postMsg(t, s, "/v1/messages", anthropicStreamRequest)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "event: error") {
			t.Fatalf("expected in-band failure, got:\n%s", rec.Body.String())
		}
		if secondary.callCount() != 0 {
			t.Fatalf("fallback attempts = %d, want 0 after content flowed", secondary.callCount())
		}
	})
}

// TestQualifiedIDDoesNotFallback: a qualified "<backend>/<model>" ID pins
// the request to that exact upstream. Even when the pinned backend's
// `fallbacks:` list names another provider, a 503 from the pinned backend
// surfaces as-is — the caller chose that upstream specifically, so falling
// back to a different provider would silently re-route a deliberate choice
// to an unrelated model (e.g. opencode-go/glm-5.3-flash → zcode on a zcode
// fallback, which then fails its own quota). Backend-level fallbacks still
// apply to unqualified routes; that is covered by the other tests in this
// file.
func TestQualifiedIDDoesNotFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		primary := newNamedScripted("fake", backend.KindOpenAIChat,
			step{resp: unavailableResponse(http.StatusServiceUnavailable, `{"error":{"message":"down"}}`)})
		secondary := newNamedScripted("second", backend.KindOpenAIChat,
			step{resp: sseResponse("text/event-stream", fullChatSSE)})
		s := newFallbackServer(t, primary, secondary,
			config.BackendConfig{
				Type:      "fake",
				APIKey:    "k",
				Fallbacks: []config.FallbackRoute{{Backend: "second"}},
			}, nil)

		rec := postMsg(t, s, "/v1/messages",
			`{"model":"fake/m1","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503 relayed from pinned backend", rec.Code)
		}
		if secondary.callCount() != 0 {
			t.Fatalf("fallback attempts = %d, want 0 (qualified ID must not fall back)", secondary.callCount())
		}
	})
}

// TestQualifiedIDMissingFromCatalogIsForwarded: a qualified ID whose pinned
// backend's catalog does not list the model is still sent to that backend.
// Catalogs are discovery hints, not an allowlist. The ID remains pinned, so
// a failure does not silently re-route to a different provider.
func TestQualifiedIDMissingFromCatalogIsForwarded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		primary := newNamedScripted("fake", backend.KindOpenAIChat,
			step{resp: unavailableResponse(http.StatusServiceUnavailable, `{"error":{"message":"down"}}`)})
		secondary := newNamedScripted("second", backend.KindOpenAIChat,
			step{resp: sseResponse("text/event-stream", fullChatSSE)})
		s := newFallbackServer(t, primary, secondary,
			config.BackendConfig{
				Type:          "fake",
				APIKey:        "k",
				RetryAttempts: intPtr(1),
				Fallbacks:     []config.FallbackRoute{{Backend: "second", Model: "rewrite-m1"}},
			}, nil)

		// scriptedBackend's catalog lists only "m1", so fake/gone is a miss.
		rec := postMsg(t, s, "/v1/messages",
			`{"model":"fake/gone","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503 relayed from pinned backend", rec.Code)
		}
		if primary.callCount() != 2 {
			t.Fatalf("primary attempts = %d, want 2 (catalog miss must still forward)", primary.callCount())
		}
		if secondary.callCount() != 0 {
			t.Fatalf("fallback attempts = %d, want 0 (qualified ID must not re-route)", secondary.callCount())
		}
	})
}

// TestRetryAttemptsConfigured: backends[].retry_attempts caps the extra
// connect-phase attempts; the last failure is the one the client sees, relayed
// like any exhausted single-backend proxy would. An explicit zero keeps one
// client request to one upstream call; an omitted setting still uses the
// default retry budget.
func TestRetryAttemptsConfigured(t *testing.T) {
	for _, tt := range []struct {
		retryAttempts int
		wantCalls     int
	}{
		{retryAttempts: 2, wantCalls: 3},
		{retryAttempts: 0, wantCalls: 1},
	} {
		t.Run(fmt.Sprintf("retry_attempts=%d", tt.retryAttempts), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				primary := newNamedScripted("fake", backend.KindOpenAIChat,
					step{resp: unavailableResponse(http.StatusServiceUnavailable, `{"error":{"message":"down"}}`)})
				s := newFallbackServer(t, primary, newNamedScripted("second", backend.KindOpenAIChat),
					config.BackendConfig{Type: "fake", APIKey: "k", RetryAttempts: intPtr(tt.retryAttempts)}, nil)

				rec := postMsg(t, s, "/v1/messages", anthropicStreamRequest)
				if rec.Code != http.StatusServiceUnavailable {
					t.Fatalf("status = %d, want 503 relayed", rec.Code)
				}
				if primary.callCount() != tt.wantCalls {
					t.Fatalf("primary attempts = %d, want %d (1 + retry_attempts)", primary.callCount(), tt.wantCalls)
				}
			})
		})
	}
}

func intPtr(v int) *int { return &v }

// TestResolveChainDedupsAndCaps: fallbacks naming the primary, disabled
// backends, or entries already in the chain are skipped, and the chain is
// capped at maxRouteChain backends including the primary.
func TestResolveChainDedupsAndCaps(t *testing.T) {
	disabled := false
	primary := newNamedScripted("fake", backend.KindOpenAIChat)
	second := newNamedScripted("second", backend.KindOpenAIChat)
	third := newNamedScripted("third", backend.KindOpenAIChat)
	fourth := newNamedScripted("fourth", backend.KindOpenAIChat)
	fifth := newNamedScripted("fifth", backend.KindOpenAIChat)
	sixth := newNamedScripted("sixth", backend.KindOpenAIChat)
	cfg := &config.Config{
		Backends: []config.BackendConfig{
			{Type: "fake", APIKey: "k", Fallbacks: []config.FallbackRoute{
				{Backend: "fake"}, // self: skipped
				{Backend: "gone"}, // not configured: skipped
				{Backend: "fourth"},
				{Backend: "fifth"},
				{Backend: "sixth"}, // beyond the cap: skipped
			}},
			{Type: "second"},
			{Type: "third", Enabled: &disabled}, // disabled: skipped
			{Type: "fourth"},
			{Type: "fifth"},
			{Type: "sixth"},
		},
		Routes: map[string]config.ModelRoute{
			"m1": {Backend: "fake", Fallbacks: []config.FallbackRoute{
				{Backend: "second", Model: "upstream-m2"},
				{Backend: "third"}, // disabled: skipped
			}},
		},
	}
	s := New(cfg, msgQuietLogger(), nil, []backend.Backend{primary, second, third, fourth, fifth, sixth})

	chain, ok := s.resolveChain(t.Context(), "m1")
	if !ok {
		t.Fatal("resolveChain failed")
	}
	var got []string
	for _, rt := range chain {
		got = append(got, rt.backend.Name()+"/"+rt.model)
	}
	// Primary keeps the inbound model name (route has no rewrite), the
	// fallback rewrites, later backend-level fallbacks inherit the primary's.
	want := []string{"fake/m1", "second/upstream-m2", "fourth/m1", "fifth/m1"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("chain = %v, want %v", got, want)
	}
}

// A discarded attempt must never pin the next Codex turn to its upstream.
func TestNativeHeadersFollowDeliveredResponse(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, fallback := range []bool{false, true} {
			t.Run(fmt.Sprintf("stream=%t/fallback=%t", stream, fallback), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					failed := &backend.Response{
						Status: http.StatusOK,
						Header: http.Header{"X-Codex-Turn-State": {"discarded"}, "X-Models-Etag": {"stale"}},
						Body:   &failingBody{},
					}
					success := jsonResponse(http.StatusOK, `{"id":"resp_1"}`)
					if stream {
						success = sseResponse("text/event-stream", "data: {\"type\":\"response.completed\"}\n\n")
					}
					success.Header.Set("X-Codex-Turn-State", "delivered")
					steps := []step{{resp: failed}}
					if !fallback {
						steps = append(steps, step{resp: success})
					}
					primary := newNamedScripted("fake", backend.KindOpenAIResponses, steps...)
					secondary := newNamedScripted("second", backend.KindOpenAIResponses, step{resp: success})
					s := newFallbackServer(t, primary, secondary, config.BackendConfig{Type: "fake"}, fallbackRoute())
					defer func() { _ = s.Close() }()
					rec := postMsg(t, s, "/v1/responses", fmt.Sprintf(`{"model":"m1","input":"hi","stream":%t}`, stream))
					h := rec.Result().Header
					if rec.Code != http.StatusOK || h.Get("X-Codex-Turn-State") != "delivered" || h.Get("X-Models-Etag") != "" {
						t.Fatalf("status %d, headers %v, body %s", rec.Code, h, rec.Body)
					}
					if (secondary.callCount() > 0) != fallback {
						t.Fatalf("unexpected fallback count %d", secondary.callCount())
					}
				})
			})
		}
	}
}

func TestFallbackPreparesOriginalRequestForNewWire(t *testing.T) {
	primary := &fakeOABackend{
		name: "fake", kinds: map[backend.Kind]bool{backend.KindOpenAIChat: true},
		status: http.StatusBadGateway, body: `{"error":{"message":"unavailable"}}`,
	}
	secondary := &fakeOABackend{name: "second", body: `{"id":"msg_1"}`}
	routes := fallbackRoute()
	routes["m1"].Fallbacks[0].Model = "replacement"
	s := newFallbackServer(t, primary, secondary,
		config.BackendConfig{Type: "fake", RetryAttempts: new(int)}, routes)
	defer func() { _ = s.Close() }()
	const raw = `{"model":"m1", "max_tokens":16, "messages":[{"role":"user","content":"hello"}]}`
	rec := postMsg(t, s, "/v1/messages", raw)
	first, second := primary.lastRequest(), secondary.lastRequest()
	if rec.Code != http.StatusOK || first == nil || second == nil {
		t.Fatalf("expected fallback, got %d %s", rec.Code, rec.Body)
	}
	if first.Kind != backend.KindOpenAIChat || first.Model != "upstream-m1" {
		t.Fatalf("unexpected first request %s/%s", first.Kind, first.Model)
	}
	first.Header.Set("X-Test", "primary")
	want := strings.Replace(raw, `"m1"`, `"replacement"`, 1)
	if second.Kind != backend.KindAnthropic || second.Header.Get("X-Test") != "" || string(second.RawBody) != want {
		t.Fatalf("unexpected fallback %s %s %s", second.Kind, second.Header, second.RawBody)
	}
}
