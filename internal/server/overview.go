package server

import (
	"fmt"
	"net/http"
	"net/url"
	"os"

	"github.com/denysvitali/llm-proxy/internal/backend"
	"github.com/denysvitali/llm-proxy/internal/stats"
)

// Build identity shown by the overview API and SPA.
const (
	proxyName    = "llm-proxy"
	proxyVersion = "0.1.0"
)

// overviewBackend describes one configured backend. It never carries key
// material — only HasKey.
type overviewBackend struct {
	Name           string            `json:"name"`
	Enabled        bool              `json:"enabled"`
	Host           string            `json:"host"`
	HasKey         bool              `json:"hasKey"`
	AuthLabel      string            `json:"authLabel"`
	AuthConfigured bool              `json:"authConfigured"`
	Models         []string          `json:"models"`
	ModelCredits   map[string]string `json:"modelCredits,omitempty"`
	CatalogOK      bool              `json:"catalogOK"`
}

type usageMetadata struct {
	Configured bool   `json:"configured"`
	Available  bool   `json:"available"`
	Error      string `json:"error,omitempty"`
}

// usageAvailability is the dashboard's view of one provider's usage card:
//
//	backend not enabled                       → unconfigured {}
//	enabled, no session or the read failed    → unavailable {configured, error?}
//	enabled, signed in and the read succeeded → available {configured, available}
//
// Only an unavailable card carries an error reason, and it may be empty.
type usageAvailability int

const (
	usageUnconfigured usageAvailability = iota
	usageUnavailable
	usageAvailable
)

func (a usageAvailability) String() string {
	switch a {
	case usageUnconfigured:
		return "unconfigured"
	case usageUnavailable:
		return "unavailable"
	case usageAvailable:
		return "available"
	default:
		return "unknown"
	}
}

// metadata renders the state; reason is kept only for an unavailable card.
func (a usageAvailability) metadata(reason string) usageMetadata {
	switch a {
	case usageUnavailable:
		return usageMetadata{Configured: true, Error: reason}
	case usageAvailable:
		return usageMetadata{Configured: true, Available: true}
	default:
		return usageMetadata{}
	}
}

// availability recovers the state a metadata value encodes.
func (m usageMetadata) availability() usageAvailability {
	switch {
	case !m.Configured:
		return usageUnconfigured
	case m.Available:
		return usageAvailable
	default:
		return usageUnavailable
	}
}

// accountUsageMetadata reports whether the dashboard should render the usage
// card of a subscription account whose provider key is its backend type. It is
// local so an account-service outage cannot delay the dashboard shell; the
// card's own request surfaces upstream failures.
func (s *Server) accountUsageMetadata(backendType string) usageMetadata {
	for _, bc := range s.cfg.Backends {
		if bc.Type == backendType && bc.IsEnabled() {
			if provider, ok := s.accountProviders[backendType]; !ok || !provider.configured() {
				return usageUnavailable.metadata("")
			}
			return usageAvailable.metadata("")
		}
	}
	return usageUnconfigured.metadata("")
}

// overviewRoute is one configured route. An empty Upstream means the requested
// model name is forwarded unchanged.
type overviewRoute struct {
	Model    string `json:"model"`
	Backend  string `json:"backend"`
	Upstream string `json:"upstream"`
}

// overviewPage carries everything rendered by the dashboard SPA.
type overviewPage struct {
	Name                  string            `json:"name"`
	Version               string            `json:"version"`
	Listen                string            `json:"listen"`
	AuthEnabled           bool              `json:"authEnabled"`
	Backends              []overviewBackend `json:"backends"`
	Routes                []overviewRoute   `json:"routes"`
	Stats                 []stats.ModelStat `json:"stats,omitempty"`
	GrokUsage             usageMetadata     `json:"grokUsage"`
	ZcodeUsage            usageMetadata     `json:"zcodeUsage"`
	MiniMaxUsage          usageMetadata     `json:"minimaxUsage"`
	OpenDesign            usageMetadata     `json:"openDesignUsage"`
	ZaiUsage              usageMetadata     `json:"zaiUsage"`
	MiniMaxTokenPlanUsage usageMetadata     `json:"minimaxTokenPlanUsage"`
	DeepSeekUsage         usageMetadata     `json:"deepseekUsage"`
	HasDefault            bool              `json:"hasDefault"`
	DefaultRoute          overviewRoute     `json:"defaultRoute"`
	ExampleModel          string            `json:"exampleModel"`
	ClaudeSnippet         string            `json:"claudeSnippet"`
	CodexSnippet          string            `json:"codexSnippet"`
}

// handleOverview serves GET /api/overview: the data backing the dashboard
// SPA. Key material is never included — only its presence.
func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.buildOverviewPage(r))
}

// buildOverviewPage collects data for the dashboard SPA. Upstream API keys are
// never included in the response; only their presence is reported.
func (s *Server) buildOverviewPage(r *http.Request) overviewPage {
	page := overviewPage{
		Name:        proxyName,
		Version:     proxyVersion,
		Listen:      s.cfg.Server.Listen,
		AuthEnabled: s.auth != nil,
		Backends:    make([]overviewBackend, 0, len(s.cfg.Backends)),
		Routes:      make([]overviewRoute, 0, len(s.cfg.Routes)),
	}

	catalogs := s.overviewCatalogs(r)
	for _, bc := range s.cfg.Backends {
		entry := overviewBackend{
			Name:    bc.Type,
			Enabled: bc.IsEnabled(),
			Host:    baseURLHost(bc.BaseURL),
		}
		if provider, ok := s.accountProviders[bc.Type]; ok {
			entry.AuthLabel = provider.label
			entry.AuthConfigured = provider.configured()
		} else {
			entry.HasKey = bc.ResolveKey(os.Getenv) != ""
			entry.AuthLabel = "API key"
			entry.AuthConfigured = entry.HasKey
		}
		if entry.Enabled {
			if models, err := catalogs[bc.Type].sorted(); err != nil {
				entry.CatalogOK = false
			} else {
				entry.CatalogOK = true
				entry.Models = make([]string, 0, len(models))
				for _, model := range models {
					entry.Models = append(entry.Models, bc.Type+"/"+model)
				}
				if credits, ok := s.backendModelCredits(bc.Type); ok {
					entry.ModelCredits = make(map[string]string, len(credits))
					for model, rate := range credits {
						entry.ModelCredits[bc.Type+"/"+model] = rate
					}
				}
			}
		}
		page.Backends = append(page.Backends, entry)
	}

	page.GrokUsage = s.accountUsageMetadata(grokUsageBackendName)
	page.ZcodeUsage = s.accountUsageMetadata(zcodeUsageBackendName)
	page.MiniMaxUsage = s.accountUsageMetadata(minimaxCodeBackendName)
	page.OpenDesign = s.openDesignUsageMetadata()
	page.ZaiUsage = s.zaiUsage.metadata()
	page.MiniMaxTokenPlanUsage = s.minimaxTokenPlanUsage.metadata()
	page.DeepSeekUsage = s.deepseekUsage.metadata()
	page.ExampleModel = exampleModel(page.Backends)

	for _, name := range s.sortedRoutes() {
		rt := s.cfg.Routes[name]
		page.Routes = append(page.Routes, overviewRoute{
			Model:    name,
			Backend:  rt.Backend,
			Upstream: rt.Model,
		})
	}
	if d := s.cfg.DefaultRoute; d.Backend != "" {
		page.HasDefault = true
		page.DefaultRoute = overviewRoute{Model: "anything unmatched", Backend: d.Backend, Upstream: d.Model}
	}

	page.Stats = s.stats.Snapshot()

	page.ClaudeSnippet = fmt.Sprintf(
		"ANTHROPIC_BASE_URL=http://%s ANTHROPIC_AUTH_TOKEN=<key> claude --model %s",
		r.Host, page.ExampleModel)
	page.CodexSnippet = fmt.Sprintf(`# ~/.codex/config.toml
[model_providers.%s]
name = %q
base_url = "http://%s/v1"
wire_api = "responses"
env_key = "LLM_PROXY_API_KEY"

# launch: codex --config model_provider=%s --model %s`,
		proxyName, proxyName, r.Host, proxyName, page.ExampleModel)
	return page
}

func (s *Server) backendModelCredits(name string) (map[string]string, bool) {
	for _, candidate := range s.backends {
		if candidate.Name() != name {
			continue
		}
		provider, ok := candidate.(interface{ ModelCredits() map[string]string })
		if !ok {
			return nil, false
		}
		return provider.ModelCredits(), true
	}
	return nil, false
}

// overviewCatalogs looks up every enabled backend's catalog concurrently. A
// configured backend without a constructed instance counts as unavailable.
func (s *Server) overviewCatalogs(r *http.Request) map[string]catalogLookup {
	out := make(map[string]catalogLookup, len(s.cfg.Backends))
	var bs []backend.Backend
	for _, bc := range s.cfg.Backends {
		if !bc.IsEnabled() {
			continue
		}
		if b, ok := s.byName[bc.Type]; ok {
			bs = append(bs, b)
		} else {
			out[bc.Type] = catalogLookup{err: fmt.Errorf("backend %q is configured but not constructed", bc.Type)}
		}
	}
	for i, lookup := range s.catalogsFor(r.Context(), bs) {
		name := bs[i].Name()
		if lookup.err != nil {
			s.logCatalogFailure(r.Context(), name, lookup.err)
		}
		out[name] = lookup
	}
	return out
}

// exampleModel picks a representative model for setup snippets: the first
// enabled backend's first model, falling back to a placeholder.
func exampleModel(backends []overviewBackend) string {
	for _, b := range backends {
		if b.Enabled && b.CatalogOK && len(b.Models) > 0 {
			return b.Models[0]
		}
	}
	return "<model>"
}

// baseURLHost extracts host:port from a base URL for display; an unset base
// URL means the backend's provider default.
func baseURLHost(raw string) string {
	if raw == "" {
		return "(provider default)"
	}
	parsedURL, err := url.Parse(raw)
	if err != nil || parsedURL.Host == "" {
		return raw
	}
	return parsedURL.Host
}
