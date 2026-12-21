// Package deepseek implements the DeepSeek API (api-docs.deepseek.com).
// DeepSeek serves native Chat Completions at the API root and Anthropic
// Messages under /anthropic; Responses requests are translated to chat.
package deepseek

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/denysvitali/llm-proxy/internal/backend"
	"github.com/denysvitali/llm-proxy/internal/backend/upstream"
)

const defaultBaseURL = "https://api.deepseek.com"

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
	backend.Register("deepseek", func(opts backend.Options) (backend.Backend, error) {
		return New(opts.BaseURL, opts.APIKey), nil
	})
}

func (c *Client) Name() string { return "deepseek" }

func (c *Client) Supports(kind backend.Kind) bool {
	return kind == backend.KindOpenAIChat || kind == backend.KindAnthropic
}

func (c *Client) Send(ctx context.Context, req *backend.Request) (*backend.Response, error) {
	if c.Key == "" {
		return nil, backend.Terminal(fmt.Errorf("deepseek backend has no API key configured"))
	}
	var url string
	switch req.Kind {
	case backend.KindOpenAIChat:
		url = c.BaseURL + "/chat/completions"
	case backend.KindAnthropic:
		url = c.BaseURL + "/anthropic/v1/messages"
	default:
		return nil, backend.Terminal(fmt.Errorf("deepseek backend does not support kind %q", req.Kind))
	}
	httpReq, err := upstream.JSONRequest(ctx, url, req.RawBody, req.Streaming)
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+c.Key)
	return upstream.SendInference(c.HTTP, httpReq, "DeepSeek", c.BaseURL, req.TracePropagation)
}

func (c *Client) Models(ctx context.Context) ([]string, error) {
	if c.Key == "" {
		return nil, backend.Terminal(fmt.Errorf("deepseek backend has no API key configured"))
	}
	httpReq, err := upstream.CatalogRequest(ctx, c.BaseURL+"/models", c.Key)
	if err != nil {
		return nil, err
	}
	resp, err := upstream.ReadCatalog(c.HTTP, httpReq, "DeepSeek")
	if err != nil {
		return nil, err
	}
	if resp.Status < 200 || resp.Status >= 300 {
		return nil, &HTTPError{Status: resp.Status, Body: resp.Body}
	}
	models, err := upstream.ModelIDs(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("decode DeepSeek models: %w", err)
	}
	return models, nil
}

type HTTPError struct {
	Status int
	Body   []byte
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("DeepSeek returned HTTP %d: %s", e.Status, strings.TrimSpace(string(e.Body)))
}
