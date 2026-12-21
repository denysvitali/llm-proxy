package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	deepseekbackend "github.com/denysvitali/llm-proxy/internal/backend/deepseek"
	"github.com/denysvitali/llm-proxy/internal/config"
)

// TestDeepSeekUsageEndToEnd drives the configured backend's balance request
// through the dashboard endpoint and overview metadata.
func TestDeepSeekUsageEndToEnd(t *testing.T) {
	if s := newTestServer(t, nil, config.BackendConfig{Type: "deepseek"}); s.deepseekUsage != nil {
		t.Fatal("keyless backend got a usage cache")
	}
	key := "good"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user/balance" || r.Header.Get("Authorization") != "Bearer "+key {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"is_available":false,"balance_infos":[{"currency":"CNY","total_balance":"0.00","granted_balance":"0.00","topped_up_balance":"0.00"}]}`)
	}))
	defer upstream.Close()
	t.Setenv("DEEPSEEK_TEST_KEY", "good")
	s := newTestServer(t, nil, config.BackendConfig{Type: "deepseek", BaseURL: upstream.URL, APIKeyEnv: "DEEPSEEK_TEST_KEY"})

	body := getExpect(t, s, "/api/deepseek/usage", http.StatusOK)
	var usage deepseekbackend.Usage
	if err := json.Unmarshal([]byte(body), &usage); err != nil || usage.Available || len(usage.Balances) != 1 || usage.Balances[0].Currency != "CNY" {
		t.Fatalf("usage = %s (%v)", body, err)
	}
	if overview := getExpect(t, s, "/api/overview", http.StatusOK); !strings.Contains(overview, `"deepseekUsage":{"configured":true,"available":true}`) {
		t.Errorf("overview missing usage metadata: %s", overview)
	}

	key = "rotated" // the configured key is now rejected
	s = newTestServer(t, nil, config.BackendConfig{Type: "deepseek", BaseURL: upstream.URL, APIKeyEnv: "DEEPSEEK_TEST_KEY"})
	if body := getExpect(t, s, "/api/deepseek/usage", http.StatusBadGateway); !strings.Contains(body, "DeepSeek rejected the API key") {
		t.Fatalf("body = %s", body)
	}
}

func getExpect(t *testing.T, s *Server, path string, want int) string {
	t.Helper()
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != want {
		t.Fatalf("GET %s = %d, want %d: %s", path, rec.Code, want, rec.Body.String())
	}
	return rec.Body.String()
}
