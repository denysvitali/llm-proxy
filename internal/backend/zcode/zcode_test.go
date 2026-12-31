package zcode

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/denysvitali/llm-proxy/internal/backend"
)

func TestSupportsAndDefaults(t *testing.T) {
	client := New("", "token")
	if client.BaseURL != defaultBaseURL {
		t.Errorf("New(\"\") BaseURL = %q, want %q", client.BaseURL, defaultBaseURL)
	}
	if got := New("https://example.test/api/v1/zcode-plan/", "token").BaseURL; got != "https://example.test/api/v1/zcode-plan" {
		t.Errorf("New trailing slash BaseURL = %q", got)
	}
	for _, test := range []struct {
		kind backend.Kind
		want bool
	}{
		{backend.KindAnthropic, true},
		{backend.KindOpenAIChat, false},
		{backend.KindOpenAIResponses, false},
		{"", false},
	} {
		if got := client.Supports(test.kind); got != test.want {
			t.Errorf("Supports(%q) = %v, want %v", test.kind, got, test.want)
		}
	}
}

func TestSendNativeEndpoints(t *testing.T) {
	const requestBody = `{"model":"glm-5.3-flash","messages":[]}`
	const responseBody = `{"id":"response-id"}`
	wantRequestBody := transformStartPlanRequest([]byte(requestBody), requestIdentity("secret", nil))
	for _, test := range []struct {
		name             string
		kind             backend.Kind
		path             string
		streaming        bool
		wantAccept       string
		wantAnthropicVer string
	}{
		{
			name:             "anthropic non-streaming",
			kind:             backend.KindAnthropic,
			path:             "/anthropic/v1/messages",
			wantAccept:       "application/json",
			wantAnthropicVer: anthropicVersion,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != test.path {
					t.Errorf("request = %s %s, want POST %s", r.Method, r.URL.Path, test.path)
				}
				received, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read request body: %v", err)
				}
				if !bytes.Equal(received, wantRequestBody) {
					t.Errorf("request body = %q, want transformed body %q", received, wantRequestBody)
				}
				if got := r.Header.Get("Authorization"); got != "Bearer secret" {
					t.Errorf("Authorization = %q, want %q", got, "Bearer secret")
				}
				if got := r.Header.Get("Content-Type"); got != "application/json" {
					t.Errorf("Content-Type = %q, want application/json", got)
				}
				if got := r.Header.Get("Accept"); got != test.wantAccept {
					t.Errorf("Accept = %q, want %q", got, test.wantAccept)
				}
				if got := r.Header.Get("Anthropic-Version"); got != test.wantAnthropicVer {
					t.Errorf("Anthropic-Version = %q, want %q", got, test.wantAnthropicVer)
				}
				_, _ = fmt.Fprint(w, responseBody)
			}))
			defer server.Close()

			response, err := New(server.URL, "secret").Send(context.Background(), &backend.Request{
				Kind:      test.kind,
				Model:     "glm-5.3-flash",
				RawBody:   []byte(requestBody),
				Streaming: test.streaming,
			})
			if err != nil {
				t.Fatalf("Send() error = %v", err)
			}
			defer func() { _ = response.Body.Close() }()
			received, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatalf("read response body: %v", err)
			}
			if !bytes.Equal(received, []byte(responseBody)) {
				t.Errorf("response body = %q, want %q", received, responseBody)
			}
		})
	}
}

func TestSendNormalizesHTTP200GatewayRejection(t *testing.T) {
	const rejection = `{"code":3012,"msg":"request has been blocked due to unusual activity."}`
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("streaming-%t", streaming), func(t *testing.T) {
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests++
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, rejection)
			}))
			defer server.Close()

			client := New(server.URL, "secret")
			response, err := client.Send(context.Background(), &backend.Request{
				Kind:      backend.KindAnthropic,
				Streaming: streaming,
			})
			if err != nil {
				t.Fatalf("Send() error = %v", err)
			}
			defer func() { _ = response.Body.Close() }()
			if response.Status != http.StatusMethodNotAllowed {
				t.Fatalf("response status = %d, want %d", response.Status, http.StatusMethodNotAllowed)
			}
			body, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatalf("read response body: %v", err)
			}
			if string(body) != rejection {
				t.Fatalf("response body = %q, want %q", body, rejection)
			}

			if _, err := client.Send(context.Background(), &backend.Request{Kind: backend.KindAnthropic}); err == nil || !strings.Contains(err.Error(), "unusual activity") {
				t.Fatalf("second Send() error = %v, want unusual-activity cooldown error", err)
			}
			if requests != 1 {
				t.Fatalf("upstream requests = %d, want 1 while cooldown is active", requests)
			}
		})
	}
}

func TestZCodeGatewayErrorStatus(t *testing.T) {
	for _, test := range []struct {
		name   string
		body   string
		status int
		ok     bool
	}{
		{name: "quota exhausted", body: `{"code":1005,"msg":"exceed quota limit"}`, status: http.StatusTooManyRequests, ok: true},
		{name: "security rejection", body: `{"code":3007,"msg":"security verification failed"}`, status: http.StatusForbidden, ok: true},
		{name: "unusual activity", body: `{"code":"3012","msg":"request has been blocked"}`, status: http.StatusMethodNotAllowed, ok: true},
		{name: "explicit unsuccessful envelope", body: `{"success":false,"code":0,"msg":"temporarily unavailable"}`, status: http.StatusBadGateway, ok: true},
		{name: "success message", body: `{"type":"message","content":[]}`, ok: false},
		{name: "unrelated code without message", body: `{"code":3012}`, ok: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			status, ok := zcodeGatewayErrorStatus([]byte(test.body))
			if ok != test.ok || status != test.status {
				t.Fatalf("zcodeGatewayErrorStatus() = (%d, %v), want (%d, %v)", status, ok, test.status, test.ok)
			}
		})
	}
}

func TestSendNormalizesGatewayRejectionBehindErrorStatus(t *testing.T) {
	const quota = `{"code":1005,"msg":"exceed quota limit"}`
	const blocked = `{"code":3012,"msg":"request has been blocked due to unusual activity."}`
	for _, test := range []struct {
		name         string
		upstream     int
		upstreamBody string
		wantStatus   int
	}{
		{
			// A spent plan quota reaches the proxy as HTTP 502. Left alone, the
			// retry loop reads that as a transient gateway fault and retries it,
			// hammering an account the gateway is already throttling.
			name:         "quota behind 502 is relayed as a rate limit",
			upstream:     http.StatusBadGateway,
			upstreamBody: quota,
			wantStatus:   http.StatusTooManyRequests,
		},
		{
			// An unrecognised code must not replace a real error status with the
			// 502 fallback, because 502 is the retryable class.
			name:         "unknown code keeps the gateway status",
			upstream:     http.StatusBadGateway,
			upstreamBody: `{"code":5001,"msg":"upstream exploded"}`,
			wantStatus:   http.StatusBadGateway,
		},
		{
			name:         "unusual activity behind 405 stays classified",
			upstream:     http.StatusMethodNotAllowed,
			upstreamBody: blocked,
			wantStatus:   http.StatusMethodNotAllowed,
		},
		{
			name:         "non-envelope error body keeps the gateway status",
			upstream:     http.StatusBadGateway,
			upstreamBody: `<html><body>bad gateway</body></html>`,
			wantStatus:   http.StatusBadGateway,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(test.upstream)
				_, _ = fmt.Fprint(w, test.upstreamBody)
			}))
			defer server.Close()

			response, err := New(server.URL, "secret").Send(context.Background(), &backend.Request{Kind: backend.KindAnthropic})
			if err != nil {
				t.Fatalf("Send() error = %v", err)
			}
			defer func() { _ = response.Body.Close() }()
			if response.Status != test.wantStatus {
				t.Fatalf("response status = %d, want %d", response.Status, test.wantStatus)
			}
			body, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatalf("read response body: %v", err)
			}
			if string(body) != test.upstreamBody {
				t.Fatalf("response body = %q, want %q", string(body), test.upstreamBody)
			}
		})
	}
}

func TestSendPreservesErrorBodyLargerThanEnvelopePeek(t *testing.T) {
	// Only a bounded prefix of a failed response is buffered, so the bytes past
	// it have to be replayed rather than dropped. The truncation also stops the
	// body from parsing as an envelope, which is what leaves the status alone.
	oversized := `{"code":5001,"msg":"` + strings.Repeat("x", gatewayEnvelopePeek) + `"}`

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = fmt.Fprint(w, oversized)
	}))
	defer server.Close()

	response, err := New(server.URL, "secret").Send(context.Background(), &backend.Request{Kind: backend.KindAnthropic})
	if err != nil {
		t.Fatalf("Send() error = %v", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.Status != http.StatusBadGateway {
		t.Fatalf("response status = %d, want %d", response.Status, http.StatusBadGateway)
	}
	got, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	if string(got) != oversized {
		t.Fatalf("response body length = %d, want %d preserved byte-for-byte", len(got), len(oversized))
	}
}

func TestSendUsesOpenSourceClientHeaders(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for name, want := range map[string]string{
			"X-ZCode-App-Version":  zcodeAppVersion,
			"X-ZCode-Agent":        "glm",
			"User-Agent":           "ZCode/" + zcodeAppVersion,
			"HTTP-Referer":         "https://zcode.z.ai",
			"X-Title":              "Z Code@electron",
			"X-Platform":           runtime.GOOS + "-" + zcodeArch(),
			"X-Release-Channel":    "production",
			"X-Client-Language":    zcodeLanguage,
			"X-Client-Timezone":    zcodeClientTimezone(),
			"X-Os-Category":        zcodeOSCategory(),
			"X-Os-Version":         zcodeOSVersion,
			"X-ZCode-Session-Type": "main",
			"X-ZCode-Query-Source": "main_turn",
			"Anthropic-Beta":       "mid-conversation-system-2026-04-07",
		} {
			if got := r.Header.Get(name); got != want {
				t.Errorf("%s = %q, want %q", name, got, want)
			}
		}
		if got := r.Header.Get("X-Session-Id"); got != "" {
			t.Errorf("X-Session-Id = %q, want omitted without client attribution", got)
		}
		wantQueryID := requestIdentity("secret", http.Header{"X-Query-Id": {"reused-query-id"}}).QueryID
		if got := r.Header.Get("X-Query-Id"); got != wantQueryID {
			t.Errorf("X-Query-Id = %q, want opaque query ID %q", got, wantQueryID)
		}
		if got := r.Header.Get("X-Request-Id"); got == "" {
			t.Error("X-Request-Id is empty")
		} else if got == "reused-request-id" {
			t.Error("X-Request-Id reused the inbound client value")
		}
		if got := r.Header.Get("X-ZCode-Trace-Id"); got == "" {
			t.Error("X-ZCode-Trace-Id is empty")
		} else if got == "reused-trace-id" {
			t.Error("X-ZCode-Trace-Id reused the inbound client value")
		}
		if got := r.Header.Get("Authorization"); got != "Bearer secret" {
			t.Errorf("Authorization = %q, want bearer token", got)
		}
		if got := r.Header.Get("X-ZCode-Api-Key"); got != "" {
			t.Errorf("X-ZCode-Api-Key was forwarded: %q", got)
		}
		// The official model-request header builders (gin/fin in the ZCode
		// runtimes) do not include X-Device-Mid; only claim/billing do.
		if got := r.Header.Get("X-Device-Mid"); got != "" {
			t.Errorf("X-Device-Mid = %q, want omitted from model requests", got)
		}
		for _, name := range []string{aliyunCaptchaHeader, aliyunCaptchaRegionHeader} {
			if got := r.Header.Get(name); got != "" {
				t.Errorf("%s = %q, want omitted from model requests", name, got)
			}
		}
		_, _ = fmt.Fprint(w, `{"ok":true}`)
	}))
	defer server.Close()

	response, err := New(server.URL, "secret").Send(context.Background(), &backend.Request{
		Kind: backend.KindAnthropic,
		Header: http.Header{
			"X-ZCode-App-Version": []string{"3.7.7"},
			"X-Title":             []string{"Z Code@test"},
			"X-Device-Mid":        []string{"untrusted-device"},
			"X-Platform":          []string{"untrusted-platform"},
			"X-ZCode-Api-Key":     []string{"must-not-forward"},
			"X-Request-Id":        []string{"reused-request-id"},
			"X-ZCode-Trace-Id":    []string{"reused-trace-id"},
			"X-Query-Id":          []string{"reused-query-id"},
		},
	})
	if err != nil {
		t.Fatalf("Send() error = %v", err)
	}
	_ = response.Body.Close()
}

type challengedCaptchaSource struct {
	taken int
}

func (s *challengedCaptchaSource) AccessToken(context.Context) (string, error) {
	return "session-token", nil
}

func (s *challengedCaptchaSource) TakeCaptchaVerifyParam(context.Context) (string, error) {
	s.taken++
	return "challenge-proof", nil
}

func TestSendUsesOptionalCaptchaOnlyAfterGatewayChallenge(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests == 1 {
			if got := r.Header.Get(aliyunCaptchaHeader); got != "" {
				t.Errorf("initial CAPTCHA = %q, want omitted", got)
			}
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, `{"code":3007,"msg":"captcha verify failed"}`)
			return
		}
		if got := r.Header.Get(aliyunCaptchaHeader); got != "challenge-proof" {
			t.Errorf("retry CAPTCHA = %q, want challenge-proof", got)
		}
		_, _ = fmt.Fprint(w, `{"type":"message","content":[]}`)
	}))
	defer server.Close()

	source := &challengedCaptchaSource{}
	client := New(server.URL, "unused")
	client.Tokens = source
	response, err := client.Send(context.Background(), &backend.Request{Kind: backend.KindAnthropic})
	if err != nil {
		t.Fatalf("Send() error = %v", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.Status != http.StatusOK || requests != 2 || source.taken != 1 {
		t.Fatalf("status=%d requests=%d proofs=%d", response.Status, requests, source.taken)
	}
}

type automaticCaptchaSource struct {
	proofs      []string
	taken       int
	invalidated []string
}

func (s *automaticCaptchaSource) AccessToken(context.Context) (string, error) {
	return "session-token", nil
}

func (s *automaticCaptchaSource) CaptchaSolverConfigured() bool { return true }

func (s *automaticCaptchaSource) TakeCaptchaVerifyParam(context.Context) (string, error) {
	if s.taken >= len(s.proofs) {
		return "", fmt.Errorf("CAPTCHA solver unavailable")
	}
	proof := s.proofs[s.taken]
	s.taken++
	return proof, nil
}

func (s *automaticCaptchaSource) InvalidateCaptcha(proof string) {
	s.invalidated = append(s.invalidated, proof)
}

func TestSendRefreshesAutomaticCaptchaAfterRejectedProof(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		switch requests {
		case 1:
			if got := r.Header.Get(aliyunCaptchaHeader); got != "" {
				t.Errorf("initial CAPTCHA = %q, want omitted", got)
			}
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, `{"code":3007,"msg":"captcha verify failed"}`)
		case 2:
			if got := r.Header.Get(aliyunCaptchaHeader); got != "proof-1" {
				t.Errorf("first retry CAPTCHA = %q, want proof-1", got)
			}
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, `{"code":3007,"msg":"captcha verify failed"}`)
		case 3:
			if got := r.Header.Get(aliyunCaptchaHeader); got != "proof-2" {
				t.Errorf("second retry CAPTCHA = %q, want proof-2", got)
			}
			_, _ = fmt.Fprint(w, `{"type":"message","content":[]}`)
		default:
			t.Fatalf("unexpected upstream request %d", requests)
		}
	}))
	defer server.Close()

	source := &automaticCaptchaSource{proofs: []string{"proof-1", "proof-2"}}
	client := New(server.URL, "unused")
	client.Tokens = source
	response, err := client.Send(context.Background(), &backend.Request{Kind: backend.KindAnthropic})
	if err != nil {
		t.Fatalf("Send() error = %v", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.Status != http.StatusOK || requests != 3 || source.taken != 2 {
		t.Fatalf("status=%d requests=%d proofs=%d", response.Status, requests, source.taken)
	}
	if len(source.invalidated) != 1 || source.invalidated[0] != "proof-1" {
		t.Fatalf("invalidated proofs = %#v, want [proof-1]", source.invalidated)
	}
}

func TestSendDoesNotHideAutomaticCaptchaSolverFailure(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprint(w, `{"code":3007,"msg":"captcha verify failed"}`)
	}))
	defer server.Close()

	source := &automaticCaptchaSource{}
	client := New(server.URL, "unused")
	client.Tokens = source
	response, err := client.Send(context.Background(), &backend.Request{Kind: backend.KindAnthropic})
	if response != nil {
		_ = response.Body.Close()
		t.Fatal("Send() returned a response after the automatic solver failed")
	}
	if err == nil || !strings.Contains(err.Error(), "obtain ZCode CAPTCHA proof") || !strings.Contains(err.Error(), "CAPTCHA solver unavailable") {
		t.Fatalf("Send() error = %v, want the solver failure", err)
	}
	if !backend.IsTerminal(err) {
		t.Fatal("automatic CAPTCHA solver failure is not terminal; the server would retry the gateway")
	}
	if requests != 1 {
		t.Fatalf("upstream requests = %d, want 1", requests)
	}
}

func TestSendReplacesClientMetadataWithDeviceIdentity(t *testing.T) {
	// Claude Code's inbound body carries its own account and session
	// identifiers in metadata.user_id; the wire body must replace them with
	// the official device identity shape instead of forwarding them.
	const claudeCodeBody = `{"model":"glm-5.3-flash","metadata":{"user_id":"user_5f3a_account_6c9f1d2e-account-uuid_session_1b2c3d4e-session-uuid"},"messages":[{"role":"user","content":"hello"}]}`
	const previousToken = "previous-session-token"
	const currentToken = "secret"
	var upstreamBody []byte
	var upstreamSessionHeader string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamBody, _ = io.ReadAll(r.Body)
		upstreamSessionHeader = r.Header.Get("X-Session-Id")
		_, _ = fmt.Fprint(w, `{"type":"message","content":[]}`)
	}))
	defer server.Close()

	manager := NewManager(filepath.Join(t.TempDir(), "zcode-auth.json"))
	if err := manager.Store.Save(&Credentials{AccessToken: previousToken}); err != nil {
		t.Fatal(err)
	}
	if err := manager.Store.Save(&Credentials{AccessToken: currentToken}); err != nil {
		t.Fatal(err)
	}
	client := New(server.URL, "")
	client.Tokens = manager
	requestHeaders := http.Header{
		"X-Session-Id": []string{"sess_proxy-session-1"},
	}
	response, err := client.Send(context.Background(), &backend.Request{
		Kind:    backend.KindAnthropic,
		RawBody: []byte(claudeCodeBody),
		Header:  requestHeaders,
	})
	if err != nil {
		t.Fatalf("Send() error = %v", err)
	}
	defer func() { _ = response.Body.Close() }()

	var sent map[string]any
	if err := json.Unmarshal(upstreamBody, &sent); err != nil {
		t.Fatalf("decode upstream body: %v", err)
	}
	metadata, ok := sent["metadata"].(map[string]any)
	if !ok || len(metadata) != 1 {
		t.Fatalf("metadata = %#v, want exactly the user_id key", sent["metadata"])
	}
	wantIdentity := requestIdentityWithDeviceMID(currentToken, requestHeaders, deviceMID(previousToken))
	wantUserID := zcodeMetadataUserID(wantIdentity)
	if got := metadata["user_id"]; got != wantUserID {
		t.Errorf("metadata.user_id = %v, want %v", got, wantUserID)
	}
	if strings.Contains(string(upstreamBody), "account-uuid") || strings.Contains(string(upstreamBody), "user_5f3a") || strings.Contains(string(upstreamBody), "proxy-session-1") {
		t.Errorf("upstream body leaks client identifiers: %s", upstreamBody)
	}
	if upstreamSessionHeader != wantIdentity.SessionID {
		t.Errorf("X-Session-Id = %q, want opaque session %q", upstreamSessionHeader, wantIdentity.SessionID)
	}
	if upstreamSessionHeader == "proxy-session-1" {
		t.Errorf("X-Session-Id forwarded client identifier: %q", upstreamSessionHeader)
	}
}

func TestNormalizedAttributionStripsInternalPrefixes(t *testing.T) {
	for _, test := range []struct {
		name     string
		value    string
		prefixes []string
		want     string
	}{
		{name: "session prefix", value: "sess_session-1", prefixes: zcodeSessionPrefixes, want: "session-1"},
		{name: "subagent prefix", value: "subagent_agent_worker-1", prefixes: zcodeSessionPrefixes, want: "worker-1"},
		{name: "query prefix", value: "query_query-1", prefixes: zcodeQueryPrefixes, want: "query-1"},
		{name: "bare prefix falls back", value: "sess_", prefixes: zcodeSessionPrefixes, want: "sess_"},
		{name: "unknown value untouched", value: "client-session", prefixes: zcodeSessionPrefixes, want: "client-session"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := normalizedAttribution(test.value, test.prefixes, "fallback"); got != test.want {
				t.Errorf("normalizedAttribution() = %q, want %q", got, test.want)
			}
		})
	}
	if got := normalizedAttribution(" ", zcodeSessionPrefixes, "fallback"); got != "fallback" {
		t.Errorf("empty attribution = %q, want fallback", got)
	}
}

func TestDeviceMIDIsStableAndSessionSpecific(t *testing.T) {
	first := deviceMID("session-one")
	if got := deviceMID(" session-one "); got != first {
		t.Fatalf("deviceMID() = %q after whitespace, want stable %q", got, first)
	}
	if got := deviceMID("session-two"); got == first {
		t.Fatalf("deviceMID() = %q for distinct sessions, want distinct identifiers", got)
	}
	if len(first) != 36 || first[8] != '-' || first[13] != '-' || first[18] != '-' || first[23] != '-' {
		t.Fatalf("deviceMID() = %q, want UUID shape", first)
	}
	if identity := requestIdentity("session-one", nil); identity.SessionID != "" || identity.QueryID != "" || identity.SessionType != "main" {
		t.Fatalf("requestIdentity() without client attribution = %#v, want no session/query IDs", identity)
	}
	identity := requestIdentity("session-one", http.Header{
		"X-Session-Id": {"subagent_agent_worker-1"},
		"X-Query-Id":   {"query_query-1"},
	})
	if identity.SessionID == "" || identity.QueryID == "" {
		t.Fatalf("requestIdentity() with client attribution = %#v, want opaque IDs", identity)
	}
	if identity.SessionType != "subagent" {
		t.Fatalf("requestIdentity() session type = %q, want subagent", identity.SessionType)
	}
	if identity.SessionID == "worker-1" || identity.QueryID == "query-1" {
		t.Fatalf("requestIdentity() leaked client attribution: %#v", identity)
	}
}

func TestSendPreservesUnusualActivityRejection(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if got := r.Header.Get(aliyunCaptchaHeader); got != "" {
			t.Errorf("captcha header = %q, want omitted", got)
		}
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = fmt.Fprint(w, `{"code":3012,"msg":"request has been blocked due to unusual activity."}`)
	}))
	defer server.Close()

	client := New(server.URL, "secret")
	response, err := client.Send(context.Background(), &backend.Request{Kind: backend.KindAnthropic})
	if err != nil {
		t.Fatalf("Send() error = %v", err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	if string(body) != `{"code":3012,"msg":"request has been blocked due to unusual activity."}` {
		t.Errorf("response body = %q, want original rejection", body)
	}
	// The rejection arms a cooldown: the next request fails fast without
	// reaching ZCode, so a blocked session stops hammering the gateway and
	// server-level fallback routes can take over.
	second, err := client.Send(context.Background(), &backend.Request{Kind: backend.KindAnthropic})
	if err == nil || !strings.Contains(err.Error(), "unusual activity") {
		t.Fatalf("second Send() error = %v, want unusual-activity cooldown error", err)
	}
	if second != nil {
		t.Fatal("second Send() returned a response during the cooldown")
	}
	if requests != 1 {
		t.Errorf("upstream requests = %d during cooldown, want 1", requests)
	}

	// Once the cooldown expires, requests reach ZCode again.
	client.blockedUntil = time.Now().Add(-time.Second)
	third, err := client.Send(context.Background(), &backend.Request{Kind: backend.KindAnthropic})
	if err != nil {
		t.Fatalf("Send() after cooldown error = %v", err)
	}
	_ = third.Body.Close()
	if requests != 2 || third.Status != http.StatusMethodNotAllowed {
		t.Fatalf("requests = %d status = %d after cooldown, want 2 and 405", requests, third.Status)
	}
}

func TestUnusualActivityCooldownDoublesAndCaps(t *testing.T) {
	client := New("", "unused")
	var previous time.Duration
	reachedCap := false
	for i := 0; i < 12; i++ {
		client.markUnusualActivity()
		pause := time.Until(client.blockedUntil)
		if pause > unusualActivityCooldownMax+time.Second {
			t.Fatalf("strike %d pause = %v, want capped at %v", i+1, pause, unusualActivityCooldownMax)
		}
		if pause >= unusualActivityCooldownMax-time.Second {
			reachedCap = true
		} else if i > 0 && pause <= previous {
			t.Fatalf("strike %d pause = %v did not grow past %v", i+1, pause, previous)
		}
		previous = pause
		// Let the cooldown lapse so the next mark counts as a fresh probe.
		client.blockedUntil = time.Now().Add(-time.Second)
	}
	if !reachedCap {
		t.Fatalf("12 strikes never reached the %v cap", unusualActivityCooldownMax)
	}

	// A successful model request forgets the strikes, so the next block
	// starts from the base pause again.
	client.clearUnusualActivity()
	if _, blocked := client.unusualActivityBlock(); blocked {
		t.Fatal("cooldown still armed after clearUnusualActivity")
	}
	client.markUnusualActivity()
	if pause := time.Until(client.blockedUntil); pause > unusualActivityCooldown {
		t.Fatalf("pause after reset = %v, want the base %v", pause, unusualActivityCooldown)
	}
}

func TestInspectRejectionClassification(t *testing.T) {
	for _, test := range []struct {
		name                string
		status              int
		body                string
		wantCaptcha         bool
		wantUnusualActivity bool
	}{
		{name: "captcha challenge", status: http.StatusForbidden, body: `{"code":3007,"msg":"captcha verify failed"}`, wantCaptcha: true},
		{name: "unusual activity on 405", status: http.StatusMethodNotAllowed, body: `{"code":3012,"msg":"request has been blocked due to unusual activity."}`, wantUnusualActivity: true},
		{name: "unusual activity on 400", status: http.StatusBadRequest, body: `{"code":3012,"msg":"request has been blocked due to unusual activity."}`, wantUnusualActivity: true},
		{name: "aliyun block page", status: http.StatusMethodNotAllowed, body: `<!doctype html><title>405</title><p>Sorry, your request has been blocked</p>`, wantCaptcha: true},
		{name: "other error code", status: http.StatusMethodNotAllowed, body: `{"code":1302,"msg":"rate limit"}`},
		{name: "success untouched", status: http.StatusOK, body: `{"type":"message"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			inspection, replay := inspectRejection(test.status, io.NopCloser(strings.NewReader(test.body)))
			replayed, err := io.ReadAll(replay)
			if err != nil {
				t.Fatalf("read replay: %v", err)
			}
			if string(replayed) != test.body {
				t.Errorf("replayed body = %q, want %q", replayed, test.body)
			}
			if inspection.captcha != test.wantCaptcha {
				t.Errorf("captcha = %v, want %v", inspection.captcha, test.wantCaptcha)
			}
			if inspection.unusualActivity != test.wantUnusualActivity {
				t.Errorf("unusualActivity = %v, want %v", inspection.unusualActivity, test.wantUnusualActivity)
			}
		})
	}
}

func TestModels(t *testing.T) {
	models, err := New("", "secret").Models(context.Background())
	if err != nil {
		t.Fatalf("Models() error = %v", err)
	}
	want := []string{"glm-5.4", "glm-5.3-flash", "glm-5.2", "glm-5-turbo"}
	if !reflect.DeepEqual(models, want) {
		t.Errorf("Models() = %#v, want %#v", models, want)
	}
	models[0] = "changed"
	models, _ = New("", "secret").Models(context.Background())
	if models[0] != want[0] {
		t.Errorf("Models() returned mutable package data: %#v", models)
	}
}

func TestSendRejectsMissingKeyAndUnsupportedKind(t *testing.T) {
	reached := false
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		reached = true
	}))
	defer server.Close()

	client := New(server.URL, "")
	if _, err := client.Send(context.Background(), &backend.Request{Kind: backend.KindAnthropic}); err == nil || !strings.Contains(err.Error(), "no ZCode session") {
		t.Fatalf("Send without key error = %v, want missing-key error", err)
	}

	client.Key = "secret"
	if _, err := client.Send(context.Background(), &backend.Request{Kind: backend.KindOpenAIResponses}); err == nil || !strings.Contains(err.Error(), "does not support") {
		t.Fatalf("Send unsupported kind error = %v, want unsupported-kind error", err)
	}
	if reached {
		t.Error("upstream called for invalid credentials or unsupported kind")
	}
}

type staticTokenSource string

func (s staticTokenSource) AccessToken(context.Context) (string, error) {
	return string(s), nil
}

func TestSendUsesTokenSourceInsteadOfConfiguredKey(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer session-token" {
			t.Errorf("Authorization = %q, want session token", got)
		}
		_, _ = fmt.Fprint(w, `{"ok":true}`)
	}))
	defer server.Close()

	client := New(server.URL, "stale-configured-key")
	client.Tokens = staticTokenSource("session-token")
	response, err := client.Send(context.Background(), &backend.Request{
		Kind:    backend.KindAnthropic,
		RawBody: []byte(`{"model":"glm-5.3-flash"}`),
	})
	if err != nil {
		t.Fatalf("Send() error = %v", err)
	}
	_ = response.Body.Close()
}

func TestBearerTokenAcceptsPrefixedKey(t *testing.T) {
	if got := bearerToken("Bearer secret"); got != "Bearer secret" {
		t.Errorf("bearerToken() = %q, want unchanged bearer token", got)
	}
}
