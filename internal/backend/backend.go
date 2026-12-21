// Package backend defines the interface every upstream provider implements
// and the shared request/response types that flow through the proxy.
package backend

import (
	"context"
	"errors"
	"net/http"
)

// Kind selects which inbound API shape the client used.
type Kind string

const (
	// KindAnthropic is the Anthropic Messages API (/v1/messages).
	KindAnthropic Kind = "anthropic"
	// KindOpenAIChat is the OpenAI Chat Completions API (/v1/chat/completions).
	KindOpenAIChat Kind = "openai-chat"
	// KindOpenAIResponses is the OpenAI Responses API (/v1/responses).
	KindOpenAIResponses Kind = "openai-responses"
)

// Request carries the decoded inbound request. RawBody keeps the exact bytes
// the client sent so passthrough backends can forward them unmodified, while
// Model holds the client-requested model name for routing decisions.
type Request struct {
	Kind      Kind
	Model     string
	RawBody   []byte
	Header    http.Header
	Streaming bool
	// TracePropagation explicitly permits W3C trace context on inference HTTP
	// requests to this backend's resolved origin. Baggage is never propagated.
	TracePropagation bool
}

// Response is what a backend hands back to the server layer: an upstream HTTP
// response whose body is streamed straight to the client (after any required
// translation).
type Response struct {
	Status int
	Header http.Header
	Body   interface {
		Read([]byte) (int, error)
		Close() error
	}
	// Exhausted marks a rejection that says this backend cannot serve the
	// model until a provider-side window resets — a daily free quota, not a
	// per-request rate limit. The status is still a 4xx and the body is the
	// provider's own verdict, so the last backend of a chain relays it
	// unchanged; an earlier one may hand the request to its fallback instead
	// of failing the client for the rest of the window.
	Exhausted bool
}

// Backend is one upstream provider. Implementations must be safe for
// concurrent use.
type Backend interface {
	// Name returns the backend identifier used in config and metrics
	// ("abliteration", "deepseek", "venice", "opencode", "opencode-zen", "opencode-go", "grok", "codex", "nous", "apodex", "zcode", "minimax-code", "mimo-token-plan").
	Name() string
	// Models lists model IDs this backend serves. Used by /v1/models and the
	// dashboard; backends with no catalog may return a static list.
	Models(ctx context.Context) ([]string, error)
	// Supports reports whether this backend accepts the given inbound API
	// shape natively (passthrough, no translation). The server translates
	// when Supports is false and a route exists.
	Supports(kind Kind) bool
	// Send forwards a request upstream and returns the raw upstream response.
	// The caller owns closing Response.Body. Implementations translate the
	// Request into their native wire format themselves.
	Send(ctx context.Context, req *Request) (*Response, error)
}

// TerminalError marks a backend error as a definitive verdict for this request
// rather than a transient transport fault. The server's retry loop relays it on
// the first attempt: a retry would fail identically, and for a provider that
// counts requests against a risk budget — the ZCode plan gateway's
// unusual-activity pause, for one — repeating it is actively harmful.
type TerminalError struct{ Err error }

func (e *TerminalError) Error() string { return e.Err.Error() }
func (e *TerminalError) Unwrap() error { return e.Err }

// Terminal marks err as a definitive verdict, opting it out of the server's
// connection-phase retries. It returns nil for a nil error so a Send can wrap
// unconditionally.
func Terminal(err error) error {
	if err == nil {
		return nil
	}
	return &TerminalError{Err: err}
}

// IsTerminal reports whether err carries a Terminal marker.
func IsTerminal(err error) bool {
	var terminal *TerminalError
	return errors.As(err, &terminal)
}

// ModelWireOverrider is an optional Backend refinement for providers whose
// native wire support varies by model. When implemented, the server consults
// SupportsModel instead of Supports to pick a wire format, so a backend can
// keep native passthrough for some models while forcing translation for
// others (e.g. an endpoint that serves one API shape reliably only for part
// of its catalog).
type ModelWireOverrider interface {
	// SupportsModel reports whether the backend accepts the given inbound API
	// shape natively for this specific model.
	SupportsModel(kind Kind, model string) bool
}

// ModelInfo is per-model capability data an upstream declares in its live
// catalog. Zero values mean "not declared"; consumers must not guess them.
type ModelInfo struct {
	ContextWindow   int
	MaxOutputTokens int
	// InputModalities lists what the model reads ("text", "image", ...).
	InputModalities []string
}

// ModelInfoProvider is an optional Backend refinement for providers whose
// catalog carries model limits. Info reflects the most recent successful
// Models call; operator model_metadata still takes precedence.
type ModelInfoProvider interface {
	ModelInfo(model string) (ModelInfo, bool)
}
