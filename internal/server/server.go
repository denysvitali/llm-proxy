// Package server implements the llm-proxy HTTP surface: Anthropic Messages,
// OpenAI Chat Completions and Responses endpoints, model routing across the
// configured backends, API-key authentication, and the dashboard.
package server

import (
	deepseekbackend "github.com/denysvitali/llm-proxy/internal/backend/deepseek"
	mtpbackend "github.com/denysvitali/llm-proxy/internal/backend/minimaxtokenplan"
	zaibackend "github.com/denysvitali/llm-proxy/internal/backend/zai"
	"net/http"

	"github.com/denysvitali/llm-proxy/internal/auth"
	"github.com/denysvitali/llm-proxy/internal/backend"
	"github.com/denysvitali/llm-proxy/internal/config"
	"github.com/denysvitali/llm-proxy/internal/stats"
	"github.com/sirupsen/logrus"
)

// Server wires configuration, authentication, and backends into the proxy
// HTTP handler. Safe for concurrent use.
type Server struct {
	cfg              *config.Config
	log              logrus.FieldLogger
	auth             *auth.Store // nil disables client authentication
	backends         []backend.Backend
	byName           map[string]backend.Backend
	updates          *updateHub
	metrics          *Metrics
	stats            *stats.Store
	accounts         AccountProviders
	accountProviders map[string]*accountProvider
	catalogs         catalogCache
	grokUsageCache   *grokUsageCache
	zcodeUsageCache  *zcodeUsageCache
	minimaxUsage     *minimaxUsageCache
	openDesignUsage  *openDesignUsageCache // nil without a usage key
	// API-key plan usage caches; nil when the backend has no API key.
	zaiUsage              *apiKeyUsageCache[zaibackend.Usage]
	minimaxTokenPlanUsage *apiKeyUsageCache[mtpbackend.Usage]
	deepseekUsage         *apiKeyUsageCache[deepseekbackend.Usage]
}

// Dependencies names the components required to assemble a Server. Backends
// must already be constructed in configuration order; Auth may be nil for
// unauthenticated loopback deployments.
type Dependencies struct {
	Config   *config.Config
	Logger   logrus.FieldLogger
	Auth     *auth.Store
	Backends []backend.Backend
	Accounts AccountProviders
}

// New builds a Server without subscription account integrations.
func New(cfg *config.Config, log logrus.FieldLogger, store *auth.Store, backends []backend.Backend) *Server {
	return NewWithDependencies(Dependencies{Config: cfg, Logger: log, Auth: store, Backends: backends})
}

// NewWithDependencies builds a Server with named account integrations.
func NewWithDependencies(deps Dependencies) *Server {
	cfg, log := deps.Config, deps.Logger
	if cfg == nil {
		cfg = &config.Config{}
	}
	if log == nil {
		log = logrus.StandardLogger()
	}
	byName := make(map[string]backend.Backend, len(deps.Backends))
	for _, b := range deps.Backends {
		byName[b.Name()] = b
	}
	cfg.Defaults()
	metrics := newMetrics()
	metrics.reg.MustRegister(newAccountSchedulerCollector(deps.Accounts))
	updates := newUpdateHub()
	store := stats.New(stats.Options{Config: cfg.Stats, Registry: metrics.reg, Log: log, Notify: updates.notify})
	return &Server{
		cfg:                   cfg,
		log:                   log,
		auth:                  deps.Auth,
		backends:              deps.Backends,
		byName:                byName,
		updates:               updates,
		metrics:               metrics,
		stats:                 store,
		accounts:              deps.Accounts,
		accountProviders:      deps.Accounts.providers(),
		catalogs:              newCatalogCache(),
		grokUsageCache:        newGrokUsageCache(deps.Accounts.Grok, grokUsageBaseURL(cfg.Backends)),
		zcodeUsageCache:       newZcodeUsageCache(deps.Accounts.ZCode),
		minimaxUsage:          newMiniMaxUsageCache(deps.Accounts.MiniMaxCode),
		openDesignUsage:       newOpenDesignUsageCache(cfg.Backends),
		zaiUsage:              newAPIKeyUsageCache[zaibackend.Usage](cfg.Backends, "zai", zaibackend.New),
		minimaxTokenPlanUsage: newAPIKeyUsageCache[mtpbackend.Usage](cfg.Backends, "minimax-token-plan", mtpbackend.New),
		deepseekUsage:         newAPIKeyUsageCache[deepseekbackend.Usage](cfg.Backends, "deepseek", deepseekbackend.New),
	}
}

// Handler returns the full proxy HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/messages", s.handleMessages)
	mux.HandleFunc("POST /v1/messages/count_tokens", s.handleCountTokens)
	mux.HandleFunc("POST /v1/chat/completions", s.handleChatCompletions)
	mux.HandleFunc("POST /v1/responses", s.handleResponses)
	mux.HandleFunc("GET /v1/models", s.handleModels)
	mux.HandleFunc("GET /stats", s.handleStats)
	mux.HandleFunc("GET /api/stats", s.handleStatsSeries)
	mux.HandleFunc("GET /api/stats/errors", s.handleStatsErrors)
	mux.HandleFunc("GET /api/requests", s.handleRequests)
	mux.HandleFunc("GET /api/requests/{id}", s.handleRequest)
	mux.HandleFunc("GET /api/shapes", s.handleShapes)
	mux.HandleFunc("GET /api/shapes/{id}", s.handleShape)
	mux.HandleFunc("GET /api/stats/backends/{backend}", s.handleStatsBackendSeries)
	mux.HandleFunc("GET /api/stats/backends/{backend}/{model}", s.handleStatsBackendSeries)
	mux.HandleFunc("GET /api/overview", s.handleOverview)
	mux.HandleFunc("GET /api/updates/ws", s.handleUpdatesWebSocket)
	mux.HandleFunc("GET /api/updates/sse", s.handleUpdatesSSE)
	mux.HandleFunc("GET /api/opendesign/usage", s.handleOpenDesignUsage)
	for pattern, handler := range s.apiKeyUsageRoutes() {
		mux.HandleFunc(pattern, handler)
	}
	for _, provider := range s.accountProviders {
		provider.registerRoutes(s, mux)
	}
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /readyz", s.handleReady)
	mux.Handle("GET /metrics", s.metrics.handler())
	mux.HandleFunc("GET /{$}", s.handleSPA)
	mux.HandleFunc("GET /{path...}", s.handleSPA)
	return s.withMiddleware(mux)
}

// Close shuts down the stats persistence layer, flushing once more.
func (s *Server) Close() error {
	s.updates.close()
	return s.stats.Close()
}
