package server

import (
	"context"
	"errors"
	"os"
	"sync"
	"time"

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

// newAPIKeyUsageCache binds to the first enabled backend of the given type.
func newAPIKeyUsageCache[T any](backends []config.BackendConfig, backendType string, fetcher func(baseURL, key string) func(context.Context) (T, error)) *apiKeyUsageCache[T] {
	for _, bc := range backends {
		if bc.Type != backendType || !bc.IsEnabled() {
			continue
		}
		key := bc.ResolveKey(os.Getenv)
		if key == "" {
			return nil
		}
		return &apiKeyUsageCache[T]{fetch: fetcher(bc.BaseURL, key)}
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
