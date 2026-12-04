// Package opencode implements OpenCode Zen's model-specific Messages, Chat
// Completions, and Responses endpoints. Both opencode and opencode-zen config
// types use this implementation.
package opencode

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/denysvitali/llm-proxy/internal/backend"
	"github.com/denysvitali/llm-proxy/internal/translate"
)

const (
	defaultBaseURL = "https://opencode.ai/zen/v1"

	// anthropicVersion is the API version header Zen expects on /messages.
	anthropicVersion = "2023-06-01"

	// Zen's free tier expects the client identity headers sent by OpenCode.
	// These values identify llm-proxy's compatibility layer, not the caller.
	openCodeUserAgent = "opencode/1.18.32 ai-sdk/provider-utils/4.0.23 runtime/bun/1.3.14"
	openCodeClient    = "cli"
	openCodeProject   = "global"

	// openCodePublicToken is the anonymous free-tier bearer Zen accepts when
	// no account key is configured.
	openCodePublicToken = "public"

	// freeTierMaxBody caps how much of a free-tier SSE body is buffered while
	// aggregating it back into a non-stream completion.
	freeTierMaxBody = 16 << 20

	// openCodeIDChars is the base62 alphabet OpenCode's identifier generator
	// uses for the random tail of session and request IDs.
	openCodeIDChars = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
)

type Client struct {
	BaseURL string
	Key     string
	HTTP    *http.Client

	quotaMu sync.Mutex
	quotas  map[string]freeQuota

	toolMapMu sync.Mutex
	toolMaps  map[string]map[string]string // session -> opencode name -> caller name
}

func New(baseURL, key string) *Client {
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	return &Client{
		BaseURL:  strings.TrimRight(baseURL, "/"),
		Key:      key,
		toolMaps: make(map[string]map[string]string),
		HTTP: &http.Client{
			Timeout: 0,
			Transport: &http.Transport{
				Proxy:                 http.ProxyFromEnvironment,
				MaxIdleConns:          100,
				IdleConnTimeout:       90 * time.Second,
				ResponseHeaderTimeout: 10 * time.Minute,
			},
		},
	}
}

// HasAPIKey reports whether an upstream API key is configured. Key presence
// does not establish model access; Zen may restrict offerings by account or
// model.
func (c *Client) HasAPIKey() bool {
	return c.Key != ""
}

func init() {
	backend.Register("opencode", func(opts backend.Options) (backend.Backend, error) {
		return New(opts.BaseURL, opts.APIKey), nil
	})
	backend.Register("opencode-zen", func(opts backend.Options) (backend.Backend, error) {
		return &zenClient{Client: New(opts.BaseURL, opts.APIKey)}, nil
	})
}

func (c *Client) Name() string { return "opencode" }

type zenClient struct{ *Client }

func (c *zenClient) Name() string { return "opencode-zen" }

// Supports reports the API shapes present across Zen's catalog. SupportsModel
// selects the documented endpoint for the particular model.
func (c *Client) Supports(kind backend.Kind) bool {
	switch kind {
	case backend.KindAnthropic, backend.KindOpenAIChat, backend.KindOpenAIResponses:
		return true
	default:
		return false
	}
}

// SupportsModel uses the endpoint table at https://opencode.ai/docs/zen/.
// Unknown models retain the Chat Completions compatibility path. Google
// generateContent and System One models have no supported proxy wire format.
func (c *Client) SupportsModel(kind backend.Kind, model string) bool {
	return c.Supports(kind) && kind == modelKind(model)
}

func modelKind(model string) backend.Kind {
	model = strings.TrimPrefix(strings.TrimPrefix(model, "opencode/"), "opencode-zen/")
	switch {
	case strings.HasPrefix(model, "gemini-"), strings.HasPrefix(model, "jev-"):
		return ""
	case strings.HasPrefix(model, "claude-"):
		return backend.KindAnthropic
	case strings.HasPrefix(model, "gpt-"), strings.HasPrefix(model, "grok-"), strings.HasPrefix(model, "muse-spark-"):
		return backend.KindOpenAIResponses
	}
	switch model {
	case "qwen3.8-flash", "qwen3.7-max", "qwen3.7-plus", "qwen3.6-plus", "qwen3.5-plus":
		return backend.KindAnthropic
	default:
		return backend.KindOpenAIChat
	}
}

// Do performs a request against the Zen API, attaching the bearer token when
// a key is configured. A nil body means no request body is sent.
func (c *Client) Do(ctx context.Context, method, path string, body []byte, accept string) (*http.Response, error) {
	return c.do(ctx, method, path, body, accept, "", false)
}

// do is the request path used by Send when it can preserve the caller's
// session affinity across retries. Zen's free tier checks for the identity
// headers emitted by the OpenCode CLI, so every Zen request carries the same
// compatibility header set.
func (c *Client) do(ctx context.Context, method, path string, body []byte, accept, session string, propagate bool) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, reader)
	if err != nil {
		return nil, err
	}
	if c.Key != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.Key)
	} else {
		// Keyless path: Zen's free tier expects the OpenCode public token.
		httpReq.Header.Set("Authorization", "Bearer "+openCodePublicToken)
	}
	httpReq.Header.Set("Anthropic-Version", anthropicVersion)
	if body != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	if accept != "" {
		httpReq.Header.Set("Accept", accept)
	}
	if session == "" {
		var err error
		session, err = newOpenCodeSessionID()
		if err != nil {
			return nil, fmt.Errorf("generate OpenCode session ID: %w", err)
		}
	}
	requestID, err := newOpenCodeRequestID()
	if err != nil {
		return nil, fmt.Errorf("generate OpenCode request ID: %w", err)
	}
	httpReq.Header.Set("User-Agent", openCodeUserAgent)
	httpReq.Header.Set("x-opencode-client", openCodeClient)
	httpReq.Header.Set("x-opencode-project", openCodeProject)
	httpReq.Header.Set("x-opencode-session", session)
	// Zen's anonymous/free relay checks the generic session alias as well as
	// the OpenCode attribution header. The official client uses this alias for
	// non-OpenCode providers, and Zen accepts it for free-tier access.
	httpReq.Header.Set("X-Session-Id", session)
	httpReq.Header.Set("x-opencode-request", requestID)
	resp, err := backend.DoInference(c.HTTP, httpReq, c.BaseURL, propagate)
	if err != nil {
		return nil, fmt.Errorf("request to OpenCode Zen failed: %w", err)
	}
	return resp, nil
}

func (c *Client) Send(ctx context.Context, req *backend.Request) (*backend.Response, error) {
	var path string
	switch req.Kind {
	case backend.KindAnthropic:
		path = "/messages"
	case backend.KindOpenAIChat:
		path = "/chat/completions"
	case backend.KindOpenAIResponses:
		path = "/responses"
	default:
		return nil, fmt.Errorf("opencode backend does not support kind %q", req.Kind)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if resp := c.freeQuotaResponse(req.Model); resp != nil {
		return resp, nil
	}

	// Free tier (no API key): rewrite the body for Zen's gates (force
	// stream, inject the OpenCode <env> block and tool signature) and always
	// negotiate SSE upstream. Non-streaming callers get the stream
	// aggregated back into a JSON completion below.
	// The existing anonymous Chat/Messages adapter does not apply to the
	// Responses protocol; Responses requests retain the caller's stream mode.
	freeTier := c.Key == "" && req.Kind != backend.KindOpenAIResponses
	body := req.RawBody

	// Generate the session id up front so the free-tier rewrite and the
	// tool-name spoofing map can be keyed on it.
	session, err := sessionForRequest(req)
	if err != nil {
		return nil, err
	}
	if req.Kind == backend.KindOpenAIResponses && len(body) > 0 {
		normalized, err := translate.NormalizeResponsesRequest(body)
		if err != nil {
			return nil, backend.Terminal(fmt.Errorf("normalize OpenCode Zen Responses request: %w", err))
		}
		body = normalized
	}
	if freeTier {
		prepared, err := prepareFreeTierBody(req.Kind, body)
		if err != nil {
			return nil, err
		}
		body = prepared
		c.setToolMap(session, computeToolNameMap(req.RawBody))
	}
	accept := "application/json"
	if freeTier || req.Streaming {
		accept = "text/event-stream"
	}
	resp, err := c.do(ctx, http.MethodPost, path, body, accept, session, req.TracePropagation)
	if err != nil {
		return nil, err
	}
	if err := c.rememberFreeQuota(req.Model, resp); err != nil {
		return nil, err
	}
	// Spoof: rename OpenCode tool calls back to the caller's original names
	// on the streamed (SSE) response for free-tier requests.
	if freeTier && req.Streaming && resp.StatusCode >= 200 && resp.StatusCode < 300 && resp.Body != nil {
		if m := c.toolMap(session); len(m) > 0 {
			resp.Body = newToolNameRenamingReader(resp.Body, m)
		}
	}
	if freeTier && !req.Streaming {
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return c.aggregateFreeTierResponse(req.Kind, session, resp)
		}
		// Error statuses (including a residual 403) are relayed verbatim.
		return &backend.Response{Status: resp.StatusCode, Header: resp.Header.Clone(), Body: resp.Body}, nil
	}
	return &backend.Response{Status: resp.StatusCode, Header: resp.Header.Clone(), Body: resp.Body}, nil
}

// aggregateFreeTierResponse consumes a free-tier SSE body and returns a
// non-stream JSON response the server's buffered relays can decode. Non-SSE
// success bodies are forwarded unchanged with their original headers.
func (c *Client) aggregateFreeTierResponse(kind backend.Kind, session string, resp *http.Response) (*backend.Response, error) {
	ct := resp.Header.Get("Content-Type")
	if !strings.Contains(ct, "text/event-stream") && !strings.Contains(ct, "stream") {
		return &backend.Response{Status: resp.StatusCode, Header: resp.Header.Clone(), Body: resp.Body}, nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, freeTierMaxBody))
	_ = resp.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("read free-tier stream: %w", err)
	}
	aggregate := translate.AggregateChatStream
	if kind == backend.KindAnthropic {
		aggregate = translate.AggregateAnthropicStream
	}
	aggregated, err := aggregate(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	// Spoof: rename OpenCode tool calls back to the caller's original names.
	aggregated = renameToolCallsInJSON(aggregated, c.toolMap(session))
	header := resp.Header.Clone()
	header.Set("Content-Type", "application/json")
	header.Del("Content-Length")
	header.Del("Content-Encoding")
	header.Del("Transfer-Encoding")
	return &backend.Response{
		Status: resp.StatusCode,
		Header: header,
		Body:   io.NopCloser(bytes.NewReader(aggregated)),
	}, nil
}

func sessionForRequest(req *backend.Request) (string, error) {
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	if session := req.Header.Get("x-opencode-session"); session != "" {
		return session, nil
	}
	session, err := newOpenCodeSessionID()
	if err != nil {
		return "", fmt.Errorf("generate OpenCode session ID: %w", err)
	}
	req.Header.Set("x-opencode-session", session)
	return session, nil
}

// openCodeIDCounter differentiates IDs minted within the same millisecond,
// matching OpenCode's per-process counter in schema/src/identifier.ts.
var openCodeIDCounter atomic.Uint32

// newOpenCodeID mints a 26-character identifier in OpenCode's descending
// format: 12 hex digits of ~(timestamp<<12 | counter) followed by 14 base62
// random characters. Zen's free-tier gate rejects session IDs outside this
// shape (wrong length or non-hex/non-base62 charset → 403).
func newOpenCodeID() (string, error) {
	ts := time.Now().UnixMilli()
	counter := openCodeIDCounter.Add(1) % 4096
	current := new(big.Int).Mul(big.NewInt(ts), big.NewInt(0x1000))
	current.Add(current, new(big.Int).SetUint64(uint64(counter)))
	value := current.Not(current) // BigInt ~current ≡ -current-1

	var b strings.Builder
	b.Grow(26)
	for i := 0; i < 6; i++ {
		shift := uint(40 - 8*i)
		byteVal := new(big.Int).Rsh(value, shift)
		byteVal.And(byteVal, big.NewInt(0xff))
		fmt.Fprintf(&b, "%02x", byteVal.Uint64())
	}

	tail := make([]byte, 14)
	if _, err := rand.Read(tail); err != nil {
		return "", err
	}
	for _, c := range tail {
		b.WriteByte(openCodeIDChars[int(c)%len(openCodeIDChars)])
	}
	return b.String(), nil
}

func newOpenCodeSessionID() (string, error) {
	id, err := newOpenCodeID()
	if err != nil {
		return "", err
	}
	return "ses_" + id, nil
}

func newOpenCodeRequestID() (string, error) {
	id, err := newOpenCodeID()
	if err != nil {
		return "", err
	}
	return "msg_" + id, nil
}

type modelList struct {
	Data []struct {
		ID string `json:"id"`
	} `json:"data"`
}

// Models lists Zen's public catalog, excluding unsupported Google and System
// One protocols. Inclusion does not guarantee account or client access.
func (c *Client) Models(ctx context.Context) ([]string, error) {
	resp, err := c.Do(ctx, http.MethodGet, "/models", nil, "application/json")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &HTTPError{Status: resp.StatusCode, Header: resp.Header.Clone(), Body: data}
	}
	var list modelList
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("decode models: %w", err)
	}
	models := make([]string, 0, len(list.Data))
	for _, m := range list.Data {
		if m.ID != "" && modelKind(m.ID) != "" {
			models = append(models, m.ID)
		}
	}
	return models, nil
}

type HTTPError struct {
	Status int
	Header http.Header
	Body   []byte
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("OpenCode Zen returned HTTP %d: %s", e.Status, strings.TrimSpace(string(e.Body)))
}

// ReadError drains an error response so its body can be surfaced to the client.
func ReadError(resp *http.Response) *HTTPError {
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return &HTTPError{Status: resp.StatusCode, Header: resp.Header.Clone(), Body: b}
}

// setToolMap stores the reverse tool-name mapping (OpenCode name -> caller
// name) for a free-tier session.
func (c *Client) setToolMap(session string, m map[string]string) {
	if session == "" || len(m) == 0 {
		return
	}
	c.toolMapMu.Lock()
	defer c.toolMapMu.Unlock()
	c.toolMaps[session] = m
}

// toolMap returns the reverse mapping for a session, or nil.
func (c *Client) toolMap(session string) map[string]string {
	c.toolMapMu.Lock()
	defer c.toolMapMu.Unlock()
	return c.toolMaps[session]
}
