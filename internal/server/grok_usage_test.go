package server

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	grokbackend "github.com/denysvitali/llm-proxy/internal/backend/grok"
	"github.com/denysvitali/llm-proxy/internal/config"
)

// serveGrokUsage reads /api/grok/usage from a signed-in proxy whose grok
// upstream answers /user with userJSON and everything else with billingJSON.
func serveGrokUsage(t *testing.T, userJSON, billingJSON string) *httptest.ResponseRecorder {
	t.Helper()
	isolatePrometheus(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/user" {
			_, _ = w.Write([]byte(userJSON))
			return
		}
		_, _ = w.Write([]byte(billingJSON))
	}))
	t.Cleanup(upstream.Close)

	grokAuth := grokbackend.NewManager(filepath.Join(t.TempDir(), "auth.json"))
	if err := grokAuth.Store.Save(&grokbackend.Token{AccessToken: "test-token"}); err != nil {
		t.Fatalf("save session: %v", err)
	}
	server := NewWithDependencies(Dependencies{
		Config: &config.Config{Backends: []config.BackendConfig{{Type: "grok", BaseURL: upstream.URL}}},
		Logger: quietLogger(), Accounts: AccountProviders{Grok: grokAuth},
	})
	server.cfg.Defaults()

	rec := httptestGet(t, server, "/api/grok/usage")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	return rec
}

func TestGrokUsageEndpoint(t *testing.T) {
	rec := serveGrokUsage(t,
		`{"data":{"user":{"id":"user-1","email":"person@example.com"}}}`,
		`{"data":{"billing":{"credits":{"creditUsagePercent":12.5,"monthlyLimit":1000,"used":125}}}}`)
	if want := `"percentUsed":12.5`; !strings.Contains(rec.Body.String(), want) {
		t.Fatalf("body missing %s: %s", want, rec.Body.String())
	}
}

func TestGrokUsageEndpointWeeklyPercentOnly(t *testing.T) {
	rec := serveGrokUsage(t,
		`{"data":{"user":{"id":"user-1","email":"person@example.com","firstName":"Denys","lastName":"Vitali","subscription":{"tier":"GrokPro"}}}}`,
		`{"data":{"billing":{"credits":{"creditUsagePercent":14,"onDemandUsed":0,"onDemandCap":0,"prepaidBalance":0,"currentPeriod":{"type":"USAGE_PERIOD_TYPE_WEEKLY","start":"2026-09-09T18:25:25.147706+00:00","end":"2026-09-16T18:25:25.147706+00:00"}}}}}`)
	body := rec.Body.String()
	for _, want := range []string{
		`"percentUsed":14`,
		`"hasPercent":true`,
		`"subscriptionTier":"GrokPro"`,
		`"periodType":"USAGE_PERIOD_TYPE_WEEKLY"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("body missing %s: %s", want, body)
		}
	}
	for _, leak := range []string{`"limitCents":`, `"usedCents":`, `"remainingCents":`} {
		if strings.Contains(body, leak) {
			t.Fatalf("percent-only payload should omit %s: %s", leak, body)
		}
	}
}
