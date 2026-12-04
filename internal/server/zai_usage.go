package server

import (
	"context"
	"errors"
	"net/http"
	"time"

	zaibackend "github.com/denysvitali/llm-proxy/internal/backend/zai"
	"github.com/denysvitali/llm-proxy/internal/config"
)

func newZaiUsageCache(backends []config.BackendConfig) *apiKeyUsageCache[zaibackend.Usage] {
	return newAPIKeyUsageCache(backends, "zai", func(baseURL, key string) func(context.Context) (zaibackend.Usage, error) {
		return zaibackend.New(baseURL, key).Usage
	})
}

func (s *Server) handleZaiUsage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	usage, err := s.zaiUsage.get(ctx)
	switch {
	case errors.Is(err, errAPIKeyUsageUnconfigured):
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "z.ai usage needs an enabled zai backend with an API key"})
	case errors.Is(err, zaibackend.ErrUsageUnauthorized):
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "Z.ai rejected the API key; check api_key_env."})
	case err != nil:
		s.log.WithError(err).Warn("z.ai usage fetch failed")
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": sanitizeUsageError(err)})
	default:
		if usage.Windows == nil {
			usage.Windows = []zaibackend.Window{}
		}
		writeJSON(w, http.StatusOK, usage)
	}
}
