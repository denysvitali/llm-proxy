package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/denysvitali/llm-proxy/internal/backend/minimaxcode"
	mtpbackend "github.com/denysvitali/llm-proxy/internal/backend/minimaxtokenplan"
	"github.com/denysvitali/llm-proxy/internal/config"
)

func TestMiniMaxTokenPlanUsageEndpoint(t *testing.T) {
	s := newTestServer(t, nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/minimax-token-plan/usage", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured status = %d", rec.Code)
	}

	fetches := 0
	remaining := 60.0
	s.minimaxTokenPlanUsage = &apiKeyUsageCache[mtpbackend.Usage]{fetch: func(context.Context) (mtpbackend.Usage, error) {
		fetches++
		return mtpbackend.Usage{FetchedAt: time.Now(), Quota: &minimaxcode.AccountQuota{FiveHour: minimaxcode.QuotaWindow{RemainingPercent: &remaining}}}, nil
	}}
	usage := readUsageTwice[mtpbackend.Usage](t, s, "/api/minimax-token-plan/usage")
	if fetches != 1 || usage.Quota == nil || *usage.Quota.FiveHour.RemainingPercent != 60 {
		t.Fatalf("fetches = %d, usage = %+v", fetches, usage)
	}

	s.minimaxTokenPlanUsage = &apiKeyUsageCache[mtpbackend.Usage]{fetch: func(context.Context) (mtpbackend.Usage, error) {
		return mtpbackend.Usage{}, mtpbackend.ErrUsageUnauthorized
	}}
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/minimax-token-plan/usage", nil))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("unauthorized status = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/overview", nil))
	if !strings.Contains(rec.Body.String(), `"minimaxTokenPlanUsage":{"configured":true,"available":true}`) {
		t.Errorf("overview missing usage metadata: %s", rec.Body.String())
	}
}

func TestMiniMaxTokenPlanUsageCacheConfig(t *testing.T) {
	t.Setenv("MTP_TEST_KEY", "k")
	if newMiniMaxTokenPlanUsageCache([]config.BackendConfig{{Type: "minimax-token-plan", APIKeyEnv: "MTP_TEST_KEY"}}) == nil {
		t.Error("configured backend has no usage cache")
	}
	if newMiniMaxTokenPlanUsageCache([]config.BackendConfig{{Type: "minimax-code"}}) != nil {
		t.Error("account backend got an API-key usage cache")
	}
}
