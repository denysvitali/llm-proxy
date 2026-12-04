package server

import (
	"context"
	"errors"
	"net/http"
	"time"

	mtpbackend "github.com/denysvitali/llm-proxy/internal/backend/minimaxtokenplan"
	"github.com/denysvitali/llm-proxy/internal/config"
)

func newMiniMaxTokenPlanUsageCache(backends []config.BackendConfig) *apiKeyUsageCache[mtpbackend.Usage] {
	return newAPIKeyUsageCache(backends, "minimax-token-plan", func(baseURL, key string) func(context.Context) (mtpbackend.Usage, error) {
		return mtpbackend.New(baseURL, key).Usage
	})
}

func (s *Server) handleMiniMaxTokenPlanUsage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	usage, err := s.minimaxTokenPlanUsage.get(ctx)
	switch {
	case errors.Is(err, errAPIKeyUsageUnconfigured):
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "MiniMax Token Plan usage needs an enabled minimax-token-plan backend with an API key"})
	case errors.Is(err, mtpbackend.ErrUsageUnauthorized):
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "MiniMax rejected the Token Plan API key; check api_key_env."})
	case err != nil:
		s.log.WithError(err).Warn("MiniMax Token Plan usage fetch failed")
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": sanitizeUsageError(err)})
	default:
		writeJSON(w, http.StatusOK, usage)
	}
}
