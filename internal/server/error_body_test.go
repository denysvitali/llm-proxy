package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/denysvitali/llm-proxy/internal/backend"
	"github.com/denysvitali/llm-proxy/internal/config"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// These tests cover gateways that answer HTTP 200 with a JSON error object
// instead of the wire format's success shape — the failure mode behind
// "body is JSON but not a Message" reaching clients (2026-08 compaction
// incident, OpenCode Zen behind Cloudflare).

const cloudflareStyleError = `{"error":{"message":"Prompt is too long","type":"invalid_request","code":2002}}`

// TestMessagesErrorBodyUnder200Native covers the native passthrough path:
// an Anthropic backend that answers 200 with an error object must reach the
// client as a clean 502 in its dialect, never verbatim.
func TestMessagesErrorBodyUnder200Native(t *testing.T) {
	upstream := newScripted(backend.KindAnthropic,
		step{resp: jsonResponse(http.StatusOK, cloudflareStyleError)},
	)
	s := newMsgServerWith(t, upstream)

	rec := postMsg(t, s, "/v1/messages", `{"model":"m1","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; body = %s", rec.Code, rec.Body.String())
	}
	parsed := decodeAnthropicError(t, rec)
	if parsed.Error.Type != "api_error" || !strings.Contains(parsed.Error.Message, "Prompt is too long") {
		t.Fatalf("expected api_error carrying upstream message, got %+v", parsed.Error)
	}
}

// TestMessagesErrorBodyUnder200Translated covers the translated buffered
// path: FromOpenAI must reject the body and exchange() must answer 502
// instead of fabricating an empty-content Message.
func TestMessagesErrorBodyUnder200Translated(t *testing.T) {
	upstream := newScripted(backend.KindOpenAIChat,
		step{resp: jsonResponse(http.StatusOK, cloudflareStyleError)},
	)
	s := newMsgServerWith(t, upstream)

	rec := postMsg(t, s, "/v1/messages", `{"model":"m1","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; body = %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	parsed := decodeAnthropicError(t, rec)
	if parsed.Error.Type != "api_error" {
		t.Fatalf("expected api_error, got %s", body)
	}
	if strings.Contains(body, `"text":""`) {
		t.Fatalf("error body must not become an empty-content message: %s", body)
	}
}

// TestOpenAIEndpointsErrorBodyUnder200 checks the Chat Completions and
// Responses endpoints' dialects.
func TestOpenAIEndpointsErrorBodyUnder200(t *testing.T) {
	for _, tt := range []struct {
		path, request, upstreamError, wantMessage string
	}{
		{"/v1/chat/completions", `{"model":"m1","messages":[{"role":"user","content":"hi"}]}`, `{"error":{"message":"overloaded","type":"server_error"}}`, "overloaded"},
		{"/v1/responses", `{"model":"m1","input":"hi"}`, `{"error":{"message":"insufficient credits","type":"insufficient_quota"}}`, "insufficient credits"},
	} {
		t.Run(tt.path, func(t *testing.T) {
			upstream := newScripted(backend.KindOpenAIResponses, step{resp: jsonResponse(http.StatusOK, tt.upstreamError)})
			s := newMsgServerWith(t, upstream)

			rec := postMsg(t, s, tt.path, tt.request)
			if rec.Code != http.StatusBadGateway {
				t.Fatalf("status = %d, want 502; body = %s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tt.wantMessage) {
				t.Fatalf("client error should carry the upstream message: %s", rec.Body.String())
			}
		})
	}
}

// TestErrorBodyUnder200Fallback covers native and translated buffered paths:
// an error envelope must not reach the client while another backend can serve.
func TestErrorBodyUnder200Fallback(t *testing.T) {
	for _, kind := range []backend.Kind{backend.KindAnthropic, backend.KindOpenAIChat, backend.KindOpenAIResponses} {
		t.Run(string(kind), func(t *testing.T) {
			primary := newNamedScripted("fake", kind,
				step{resp: jsonResponse(http.StatusOK, cloudflareStyleError)})
			secondary := newNamedScripted("second", backend.KindAnthropic,
				step{resp: jsonResponse(http.StatusOK, `{"id":"msg_fallback","type":"message","role":"assistant","model":"upstream-m1","content":[{"type":"text","text":"fallback answer"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":2}}`)})
			s := newFallbackServer(t, primary, secondary,
				config.BackendConfig{Type: "fake", APIKey: "k"}, fallbackRoute())

			rec := postMsg(t, s, "/v1/messages", `{"model":"m1","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "fallback answer") || strings.Contains(rec.Body.String(), "Prompt is too long") {
				t.Fatalf("status = %d, body = %s; want only fallback success", rec.Code, rec.Body.String())
			}
			if primary.callCount() != 1 || secondary.callCount() != 1 {
				t.Fatalf("attempts = %d primary, %d fallback; want 1 each", primary.callCount(), secondary.callCount())
			}
			if got := testutil.ToFloat64(s.metrics.fallbacks.WithLabelValues("fake", "second")); got != 1 {
				t.Fatalf("fallback metric = %v, want 1", got)
			}
		})
	}
}

// TestErrorShapedBodyNarrowness pins the guard's conservative behavior:
// non-JSON and JSON without an error object relay untouched.
func TestErrorShapedBodyNarrowness(t *testing.T) {
	for _, body := range []string{
		fullAnthropicSSE,
		`{"id":"msg_1","type":"message","content":[]}`,
		`not json at all`,
		`[1,2,3]`,
	} {
		if err := errorShapedBody([]byte(body)); err != nil {
			t.Fatalf("errorShapedBody(%q) = %v, want nil", body, err)
		}
	}
	if err := errorShapedBody([]byte(cloudflareStyleError)); err == nil {
		t.Fatalf("errorShapedBody missed an explicit error object")
	}
	// A literal null error key is not an error.
	if err := errorShapedBody([]byte(`{"id":"x","error":null}`)); err != nil {
		t.Fatalf(`errorShapedBody with "error":null = %v, want nil`, err)
	}
}

// jsonResponse builds a 2xx response with application/json content.
func jsonResponse(status int, body string) *backend.Response {
	header := http.Header{}
	header.Set("Content-Type", "application/json")
	return &backend.Response{
		Status: status,
		Header: header,
		Body:   io.NopCloser(strings.NewReader(body)),
	}
}

// TestRelayTranslatedItemLimitGap checks that an item-limit rejection relayed
// on a translated wire keeps the provider message and appends the parseable
// compaction hint sized from the request payload.
func TestRelayTranslatedItemLimitGap(t *testing.T) {
	upstream := `{"error":{"code":"context_length_exceeded","message":"Input is too long: conversation history exceeds the limit on input items (1052 > 1000 items)."}}`
	resp := &backend.Response{Status: http.StatusBadRequest, Header: http.Header{"Content-Type": []string{"application/json"}}}
	payload := []byte(`{"model":"m","messages":[` + strings.Repeat(`{"role":"user","content":"x"},`, 999) + `{"role":"user","content":"end"}]}`) // ~11k bytes → ~3.7k tokens
	rec := httptest.NewRecorder()
	body := relayTranslatedUpstreamError(rec, anthropicDialect(), resp, []byte(upstream), estimateTokens(payload))
	var relayed struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &relayed); err != nil {
		t.Fatalf("decode relayed body: %v", err)
	}
	if !strings.Contains(relayed.Error.Message, "exceeds the limit on input items (1052 > 1000 items)") {
		t.Fatalf("provider message missing: %s", relayed.Error.Message)
	}
	if !strings.Contains(relayed.Error.Message, "prompt is too long:") {
		t.Fatalf("compaction hint missing: %s", relayed.Error.Message)
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}

	// A rejection without an item-limit shape stays untouched.
	plain := `{"error":{"message":"daily quota exhausted"}}`
	rec2 := httptest.NewRecorder()
	body2 := relayTranslatedUpstreamError(rec2, anthropicDialect(), resp, []byte(plain), estimateTokens(payload))
	if !strings.Contains(string(body2), "daily quota exhausted") || strings.Contains(string(body2), "prompt is too long") {
		t.Fatalf("non-item-limit message altered: %s", body2)
	}
}

func TestOversizedBufferedResponseDoesNotCommitPartialJSON(t *testing.T) {
	upstream := newScripted(backend.KindAnthropic, step{resp: jsonResponse(http.StatusOK,
		`{"text":"`+strings.Repeat("x", maxBufferedResponse)+`"}`)})
	s := newMsgServerWith(t, upstream)
	defer func() { _ = s.Close() }()
	rec := postMsg(t, s, "/v1/messages", `{"model":"m1","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "buffer limit") || upstream.callCount() != 1 {
		t.Fatalf("got status %d, %d bytes, %d attempts", rec.Code, rec.Body.Len(), upstream.callCount())
	}
}
