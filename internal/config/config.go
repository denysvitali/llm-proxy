// Package config loads llm-proxy configuration from flags, environment
// variables (LLM_PROXY_ prefix), a YAML file, then defaults.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/denysvitali/llm-proxy/internal/backend"
)

// BackendConfig is one upstream provider entry.
type BackendConfig struct {
	// Type is the registered backend identifier ("venice", "opencode", "opencode-zen", "opencode-go",
	// "grok", "nous", "apodex", "zcode", "minimax-code", "minimax-token-plan", "mimo-token-plan", ...). Valid types come from the backend registry;
	// binaries populate it by importing internal/backend/all.
	Type string `mapstructure:"type"`
	// BaseURL overrides the provider default endpoint.
	BaseURL string `mapstructure:"base_url"`
	// APIKeyEnv names an environment variable holding the upstream key; this
	// keeps secrets out of the config file itself.
	APIKeyEnv string `mapstructure:"api_key_env"`
	// APIKey is a literal upstream key. Only used when APIKeyEnv is unset.
	APIKey string `mapstructure:"api_key"`
	// Enabled defaults to true; set false to compile the backend out of routing.
	Enabled *bool `mapstructure:"enabled"`
	// DefaultModel is used when a client model cannot be routed to this
	// backend's catalog.
	DefaultModel string `mapstructure:"default_model"`
	// FreeOnly restricts the backend to zero-cost models. Only backends with
	// published pricing (venice) honor it; others ignore the flag.
	FreeOnly bool `mapstructure:"free_only"`
	// TracePropagation opts this trusted backend into outbound W3C trace
	// context on inference requests. Default false; baggage is never sent.
	TracePropagation bool `mapstructure:"trace_propagation"`
	// Fallbacks names alternate backends (with optional model rewrites) that
	// serve the request when this backend fails before anything has reached
	// the client. Tried in order after the primary route's own fallbacks.
	Fallbacks []FallbackRoute `mapstructure:"fallbacks"`
	// RetryAttempts caps the extra connection-phase attempts made after a
	// transient upstream failure while nothing has been forwarded. Nil means
	// the built-in default (3). An explicit zero makes one request one
	// upstream call.
	RetryAttempts *int `mapstructure:"retry_attempts"`
	// RetryMaxBackoff caps a single retry pause (exponential backoff from
	// 750ms, and provider Retry-After values). Zero means 30s.
	RetryMaxBackoff time.Duration `mapstructure:"retry_max_backoff"`
	// ModelMetadata supplies operator-verified catalog hints for exact model IDs.
	ModelMetadata []ModelMetadata `mapstructure:"model_metadata"`
	// UsageKeyEnv names an environment variable holding a separate account
	// credential used only for plan-usage reads (opendesign: the account
	// control key). Inference never uses it.
	UsageKeyEnv string `mapstructure:"usage_key_env"`
	// WorkspaceID selects the account workspace whose plan usage is shown
	// (opendesign). Empty means the account's default workspace.
	WorkspaceID string `mapstructure:"workspace_id"`
}

// FallbackRoute is one alternate backend for a failing route: the backend
// takes the request, with the model optionally rewritten for that backend.
type FallbackRoute struct {
	Backend string `mapstructure:"backend"`
	Model   string `mapstructure:"model"`
}

// ModelRoute maps an inbound model name to backend + upstream model.
type ModelRoute struct {
	Backend string `mapstructure:"backend"`
	Model   string `mapstructure:"model"`
	// Fallbacks are tried in order when the primary backend fails before
	// anything has reached the client.
	Fallbacks []FallbackRoute `mapstructure:"fallbacks"`
}

// ServerConfig holds listener settings.
type ServerConfig struct {
	Listen       string `mapstructure:"listen"`
	MaxBodyBytes int64  `mapstructure:"max_body_bytes"`
	// TLSCertFile and TLSKeyFile are a PEM certificate and its matching private
	// key. Both empty keeps the listener plaintext; setting one without the
	// other is rejected. There is no option to skip certificate verification.
	TLSCertFile string `mapstructure:"tls_cert_file"`
	TLSKeyFile  string `mapstructure:"tls_key_file"`
}

// AuthConfig controls the user API-key store.
type AuthConfig struct {
	// File is the JSON key-store path. Empty disables authentication
	// (loopback-only deployments).
	File string `mapstructure:"file"`
}

// StatsConfig controls usage-stats persistence and retention.
type StatsConfig struct {
	// PersistFile is the JSON snapshot path. Empty disables persistence.
	PersistFile string `mapstructure:"persist_file"`
	// PersistInterval is how often the in-memory stats are flushed to disk.
	PersistInterval time.Duration `mapstructure:"persist_interval"`
	// RetentionDays drops buckets older than this (0 = keep forever).
	RetentionDays int `mapstructure:"retention_days"`
	// RedisURL enables shared stats and dashboard update notifications. Empty
	// keeps the process-local stats implementation.
	RedisURL string `mapstructure:"redis_url"`
	// RedisKeyPrefix namespaces this proxy's keys in the shared Redis service.
	RedisKeyPrefix string `mapstructure:"redis_key_prefix"`
}

// Config is the whole configuration document.
type Config struct {
	BaseURL string `mapstructure:"base_url"`
	// GrokAuthFile stores the xAI account session used by the Grok
	// subscription backend. It is not an API key.
	GrokAuthFile string `mapstructure:"grok_auth_file"`
	// WorkBuddyAuthFile is the WorkBuddy desktop session. The proxy reads it
	// on every request, so signing in or switching accounts needs no restart.
	WorkBuddyAuthFile string `mapstructure:"workbuddy_auth_file"`
	// CodexAuthFile stores the ChatGPT OAuth session used by the Codex
	// subscription backend. It is populated by device-code login.
	CodexAuthFile string `mapstructure:"codex_auth_file"`
	// ZCodeAuthFile stores the ZCode OAuth session used by the Start Plan
	// backend. It is populated by browser login and is not an API key.
	ZCodeAuthFile string `mapstructure:"zcode_auth_file"`
	// ZCodeAutoClaim defaults to true for an enabled ZCode backend.
	ZCodeAutoClaim *bool `mapstructure:"zcode_auto_claim"`
	// MiniMaxCodeAuthFile stores the MiniMax Code OAuth device session.
	MiniMaxCodeAuthFile string `mapstructure:"minimax_code_auth_file"`
	// MiniMaxCodeAutoCheckin defaults to true for an enabled MiniMax backend.
	MiniMaxCodeAutoCheckin *bool           `mapstructure:"minimax_code_auto_checkin"`
	Server                 ServerConfig    `mapstructure:"server"`
	Auth                   AuthConfig      `mapstructure:"auth"`
	Backends               []BackendConfig `mapstructure:"backends"`
	Stats                  StatsConfig     `mapstructure:"stats"`

	// Routes maps inbound model name -> explicit route. Models not listed are
	// matched against each enabled backend's catalog (first match wins in
	// Backends order), then fall back to DefaultRoute.
	Routes map[string]ModelRoute `mapstructure:"routes"`
	// DefaultRoute is used when no route or catalog match exists.
	DefaultRoute ModelRoute `mapstructure:"default_route"`

	LogLevel  string `mapstructure:"log_level"`
	LogFormat string `mapstructure:"log_format"`
}

// Defaults fills zero-value fields with the documented defaults.
func (c *Config) Defaults() {
	if c.GrokAuthFile == "" {
		home, err := os.UserHomeDir()
		if err == nil {
			c.GrokAuthFile = filepath.Join(home, ".config", "grok-proxy", "auth.json")
		}
	}
	if c.WorkBuddyAuthFile == "" {
		home, err := os.UserHomeDir()
		if err == nil {
			c.WorkBuddyAuthFile = filepath.Join(home, ".config", "llm-proxy", "workbuddy-auth.json")
		}
	}
	if c.CodexAuthFile == "" {
		home, err := os.UserHomeDir()
		if err == nil {
			c.CodexAuthFile = filepath.Join(home, ".config", "llm-proxy", "codex-auth.json")
		}
	}
	if c.ZCodeAuthFile == "" {
		home, err := os.UserHomeDir()
		if err == nil {
			c.ZCodeAuthFile = filepath.Join(home, ".config", "llm-proxy", "zcode-auth.json")
		}
	}
	if c.MiniMaxCodeAuthFile == "" {
		home, err := os.UserHomeDir()
		if err == nil {
			c.MiniMaxCodeAuthFile = filepath.Join(home, ".config", "llm-proxy", "minimax-code-auth.json")
		}
	}
	if c.Server.Listen == "" {
		c.Server.Listen = "127.0.0.1:8090"
	}
	if c.Server.MaxBodyBytes == 0 {
		c.Server.MaxBodyBytes = 16 << 20
	}
	if c.LogLevel == "" {
		c.LogLevel = "info"
	}
	if c.LogFormat == "" {
		c.LogFormat = "text"
	}
	if c.Stats.RedisURL != "" && c.Stats.RedisKeyPrefix == "" {
		c.Stats.RedisKeyPrefix = "llm-proxy:stats:"
	}
	if c.Routes == nil {
		c.Routes = map[string]ModelRoute{}
	}
	if c.Stats.PersistFile != "" && c.Stats.PersistInterval == 0 {
		c.Stats.PersistInterval = 60 * time.Second
	}
}

// Validate reports misconfiguration that would only surface at request time
// otherwise.
func (c *Config) Validate() error {
	if strings.TrimSpace(c.Server.Listen) == "" {
		return fmt.Errorf("server.listen must not be empty")
	}
	if (c.Server.TLSCertFile == "") != (c.Server.TLSKeyFile == "") {
		return fmt.Errorf("server.tls_cert_file and server.tls_key_file must both be set or both be empty")
	}
	seen := map[string]bool{}
	// Keep pre-account-session Grok configs loadable during migration. The
	// Grok backend ignores these legacy fields and uses its TokenSource.
	for _, b := range c.Backends {
		if !backend.Has(b.Type) {
			return fmt.Errorf("backends: unknown type %q (registered: %v)", b.Type, backend.Names())
		}
		if seen[b.Type] {
			return fmt.Errorf("backends: duplicate type %q", b.Type)
		}
		seen[b.Type] = true
		if err := validateModelMetadata(b.ModelMetadata); err != nil {
			return fmt.Errorf("backends[%s]: %w", b.Type, err)
		}
	}
	for name, r := range c.Routes {
		if !backend.Has(r.Backend) {
			return fmt.Errorf("routes[%s]: unknown backend %q (registered: %v)", name, r.Backend, backend.Names())
		}
		if err := validateFallbacks(fmt.Sprintf("routes[%s]", name), r.Fallbacks, seen); err != nil {
			return err
		}
	}
	if err := validateFallbacks("default_route", c.DefaultRoute.Fallbacks, seen); err != nil {
		return err
	}
	if d := c.DefaultRoute.Backend; d != "" && !seen[d] {
		return fmt.Errorf("default_route: unknown backend %q", d)
	}
	for _, b := range c.Backends {
		_ = b.Enabled
		if err := validateFallbacks(fmt.Sprintf("backends[%s]", b.Type), b.Fallbacks, seen); err != nil {
			return err
		}
		if b.RetryAttempts != nil && *b.RetryAttempts < 0 {
			return fmt.Errorf("backends[%s]: retry_attempts must not be negative, got %d", b.Type, *b.RetryAttempts)
		}
		if b.RetryMaxBackoff != 0 && b.RetryMaxBackoff < time.Second {
			return fmt.Errorf("backends[%s]: retry_max_backoff must be at least 1s, got %v", b.Type, b.RetryMaxBackoff)
		}
	}
	if c.Stats.PersistInterval != 0 && c.Stats.PersistInterval < 5*time.Second {
		return fmt.Errorf("stats.persist_interval must be at least 5s, got %v", c.Stats.PersistInterval)
	}
	return nil
}

// validateFallbacks checks that every fallback names a configured backend
// type. seen maps backend types present in this config; a fallback may point
// at a backend type that is valid but not configured only when the registry
// knows it, so unknown types are rejected here and missing ones at request
// time.
func validateFallbacks(where string, fallbacks []FallbackRoute, seen map[string]bool) error {
	for _, f := range fallbacks {
		if !backend.Has(f.Backend) {
			return fmt.Errorf("%s: fallbacks: unknown backend %q (registered: %v)", where, f.Backend, backend.Names())
		}
		if !seen[f.Backend] {
			return fmt.Errorf("%s: fallbacks: backend %q is not configured", where, f.Backend)
		}
	}
	return nil
}

// BackendByType returns the backend entry of the given type.
func (c *Config) BackendByType(t string) (BackendConfig, bool) {
	for _, b := range c.Backends {
		if b.Type == t {
			return b, true
		}
	}
	return BackendConfig{}, false
}

// EnabledBackends returns entries whose Enabled flag is not false, in
// configuration order.
func (c *Config) EnabledBackends() []BackendConfig {
	out := make([]BackendConfig, 0, len(c.Backends))
	for _, b := range c.Backends {
		if b.IsEnabled() {
			out = append(out, b)
		}
	}
	return out
}

// ResolveKey returns the upstream key for a backend: env var first, literal second.
func (b BackendConfig) ResolveKey(lookup func(string) string) string {
	if b.APIKeyEnv != "" && lookup != nil {
		if v := lookup(b.APIKeyEnv); v != "" {
			return v
		}
	}
	return b.APIKey
}

// ResolveUsageKey returns the plan-usage credential named by UsageKeyEnv.
func (b BackendConfig) ResolveUsageKey(lookup func(string) string) string {
	if b.UsageKeyEnv == "" || lookup == nil {
		return ""
	}
	return lookup(b.UsageKeyEnv)
}

// IsEnabled reports whether the backend participates in routing.
func (b BackendConfig) IsEnabled() bool {
	return b.Enabled == nil || *b.Enabled
}
