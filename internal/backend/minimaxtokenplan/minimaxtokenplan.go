// Package minimaxtokenplan implements MiniMax Token Plan (now M Plan) access
// with a plan API key (sk-cp-…). MiniMax serves all three wire formats
// natively from one origin, so no request shape needs translation.
package minimaxtokenplan

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/denysvitali/llm-proxy/internal/backend"
	"github.com/denysvitali/llm-proxy/internal/backend/upstream"
)

const (
	// defaultBaseURL is the global origin; mainland China accounts use
	// https://api.minimaxi.com.
	defaultBaseURL = "https://api.minimax.io"

	anthropicPath = "/anthropic/v1/messages"
	chatPath      = "/v1/chat/completions"
	responsesPath = "/v1/responses"
	modelsPath    = "/v1/models"

	anthropicVersion = "2023-06-01"
)

// fallbackModels is served when the live catalog cannot be read.
var fallbackModels = []string{"MiniMax-M4", "MiniMax-M3.1-Flash"}

type Client struct {
	BaseURL string
	Key     string
	HTTP    *http.Client
}

func New(baseURL, key string) *Client {
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Key:     key,
		HTTP:    upstream.NewClient(15 * time.Minute),
	}
}

func init() {
	backend.Register("minimax-token-plan", func(opts backend.Options) (backend.Backend, error) {
		return New(opts.BaseURL, opts.APIKey), nil
	})
}

func (c *Client) Name() string { return "minimax-token-plan" }

func (c *Client) Supports(kind backend.Kind) bool {
	_, ok := endpoint(kind)
	return ok
}

func endpoint(kind backend.Kind) (string, bool) {
	switch kind {
	case backend.KindAnthropic:
		return anthropicPath, true
	case backend.KindOpenAIChat:
		return chatPath, true
	case backend.KindOpenAIResponses:
		return responsesPath, true
	default:
		return "", false
	}
}

func (c *Client) Send(ctx context.Context, req *backend.Request) (*backend.Response, error) {
	if c.Key == "" {
		return nil, fmt.Errorf("MiniMax Token Plan backend has no API key configured")
	}
	path, ok := endpoint(req.Kind)
	if !ok {
		return nil, fmt.Errorf("MiniMax Token Plan backend does not support kind %q", req.Kind)
	}
	httpReq, err := upstream.JSONRequest(ctx, c.BaseURL+path, req.RawBody, req.Streaming)
	if err != nil {
		return nil, err
	}
	if req.Kind == backend.KindAnthropic {
		httpReq.Header.Set("X-Api-Key", c.Key)
		httpReq.Header.Set("Anthropic-Version", anthropicVersion)
	} else {
		httpReq.Header.Set("Authorization", "Bearer "+c.Key)
	}
	return upstream.SendInference(c.HTTP, httpReq, "MiniMax Token Plan", c.BaseURL, req.TracePropagation)
}

// Models reads MiniMax's live catalog so new releases appear without a proxy
// upgrade, falling back to the documented plan models when it is unreachable.
func (c *Client) Models(ctx context.Context) ([]string, error) {
	if models, err := c.liveModels(ctx); err == nil && len(models) > 0 {
		return models, nil
	} else if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return append([]string(nil), fallbackModels...), nil
}

func (c *Client) liveModels(ctx context.Context) ([]string, error) {
	httpReq, err := upstream.CatalogRequest(ctx, c.BaseURL+modelsPath, c.Key)
	if err != nil {
		return nil, err
	}
	resp, err := upstream.ReadCatalog(c.HTTP, httpReq, "MiniMax Token Plan")
	if err != nil {
		return nil, err
	}
	if resp.Status < 200 || resp.Status >= 300 {
		return nil, fmt.Errorf("MiniMax Token Plan catalog returned HTTP %d", resp.Status)
	}
	return upstream.ModelIDs(resp.Body)
}
