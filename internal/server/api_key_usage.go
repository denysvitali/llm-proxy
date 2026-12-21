package server

import (
	"context"
	"errors"
	"net/http"
	"os"
	"sync"
	"time"

	deepseekbackend "github.com/denysvitali/llm-proxy/internal/backend/deepseek"
	mtpbackend "github.com/denysvitali/llm-proxy/internal/backend/minimaxtokenplan"
	zaibackend "github.com/denysvitali/llm-proxy/internal/backend/zai"
	"github.com/denysvitali/llm-proxy/internal/config"
)

const apiKeyUsageTTL = time.Minute

var errAPIKeyUsageUnconfigured = errors.New("usage needs an enabled backend with an API key")

// apiKeyUsageCache keeps one short-lived plan usage snapshot for a backend
// whose quota is readable with its configured API key. Failed refreshes keep
// the previous value and return the error. A nil cache means unconfigured.
type apiKeyUsageCache[T any] struct {
	fetch func(context.Context) (T, error)
	mu    sync.Mutex
	value *T
	at    time.Time
}

// usageClient reads a plan usage snapshot with its configured API key.
type usageClient[T any] interface {
	Usage(context.Context) (T, error)
}

// newAPIKeyUsageCache binds to the first enabled backend of the given type,
// building its client with the backend package's New(baseURL, key).
func newAPIKeyUsageCache[T any, C usageClient[T]](backends []config.BackendConfig, backendType string, newClient func(baseURL, key string) C) *apiKeyUsageCache[T] {
	for _, bc := range backends {
		if bc.Type != backendType || !bc.IsEnabled() {
			continue
		}
		key := bc.ResolveKey(os.Getenv)
		if key == "" {
			return nil
		}
		return &apiKeyUsageCache[T]{fetch: newClient(bc.BaseURL, key).Usage}
	}
	return nil
}

func (c *apiKeyUsageCache[T]) get(ctx context.Context) (T, error) {
	var zero T
	if c == nil || c.fetch == nil {
		return zero, errAPIKeyUsageUnconfigured
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if c.value != nil && usageSnapshotStateAt(true, c.at, apiKeyUsageTTL, now) == usageSnapshotFresh {
		return *c.value, nil
	}
	usage, err := c.fetch(ctx)
	if err != nil {
		return zero, err
	}
	c.value, c.at = &usage, now
	return usage, nil
}

// metadata stays local so a provider outage cannot delay the dashboard shell.
func (c *apiKeyUsageCache[T]) metadata() usageMetadata {
	if c == nil {
		return usageUnconfigured.metadata("")
	}
	return usageAvailable.metadata("")
}

// apiKeyUsageText is the client-facing copy for one provider's usage
// endpoint; Unauthorized is the backend's rejected-key sentinel.
type apiKeyUsageText struct {
	Provider     string
	Backend      string
	Unauthorized error
	BadKey       string
}

// apiKeyUsageHandler serves one provider's cached usage snapshot. It reads
// *cache per request, so every API-key usage endpoint shares one status
// contract and tests may swap the cache.
func apiKeyUsageHandler[T any](s *Server, cache **apiKeyUsageCache[T], text apiKeyUsageText) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		usage, err := (*cache).get(ctx)
		switch {
		case errors.Is(err, errAPIKeyUsageUnconfigured):
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": text.Provider + " usage needs an enabled " + text.Backend + " backend with an API key"})
		case errors.Is(err, text.Unauthorized):
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": text.BadKey})
		case err != nil:
			s.log.WithError(err).Warn(text.Provider + " usage fetch failed")
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": sanitizeUsageError(err)})
		default:
			writeJSON(w, http.StatusOK, usage)
		}
	}
}

// apiKeyUsageRoutes lists the usage endpoints of API-key plans.
func (s *Server) apiKeyUsageRoutes() map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"GET /api/zai/usage": apiKeyUsageHandler(s, &s.zaiUsage, apiKeyUsageText{
			Provider: "Z.ai", Backend: "zai", Unauthorized: zaibackend.ErrUsageUnauthorized,
			BadKey: "Z.ai rejected the API key; check api_key_env.",
		}),
		"GET /api/minimax-token-plan/usage": apiKeyUsageHandler(s, &s.minimaxTokenPlanUsage, apiKeyUsageText{
			Provider: "MiniMax Token Plan", Backend: "minimax-token-plan", Unauthorized: mtpbackend.ErrUsageUnauthorized,
			BadKey: "MiniMax rejected the Token Plan API key; check api_key_env.",
		}),
		"GET /api/deepseek/usage": apiKeyUsageHandler(s, &s.deepseekUsage, apiKeyUsageText{
			Provider: "DeepSeek", Backend: "deepseek", Unauthorized: deepseekbackend.ErrUsageUnauthorized,
			BadKey: "DeepSeek rejected the API key; check api_key_env.",
		}),
	}
}
