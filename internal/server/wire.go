package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/denysvitali/llm-proxy/internal/backend"
	"github.com/denysvitali/llm-proxy/internal/jsonscan"
	"github.com/denysvitali/llm-proxy/internal/shape"
	"github.com/denysvitali/llm-proxy/internal/translate"
	"github.com/sirupsen/logrus"
)

// Wire definitions describe how each inbound API reaches an upstream API.
// The matrix and selection policy are independent of HTTP delivery:
// exchange.go executes the chosen path, and client_dialect.go writes
// protocol-specific errors and stream failures.

// streamTranslator consumes an upstream SSE stream and emits client-dialect
// events. Fail must report a break after output in the same dialect.
type streamTranslator interface {
	Consume(io.Reader) error
	Fail(message string)
}

// translateEnv carries everything a conversion needs about one request.
type translateEnv struct {
	modelSpan       jsonscan.Value
	clientShape     *shape.Node
	flattened       bool
	anthropic       *translate.Request
	kind            backend.Kind // inbound API the client spoke
	body            []byte       // raw inbound request body
	model           string       // upstream model name sent to the backend
	clientModel     string       // model name echoed back to the client
	streaming       bool         // client requested an SSE stream
	reasoningEffort string       // Codex selector effort, applied only to Codex Responses wire
}

// translationPath converts one inbound API shape onto one backend wire format.
// decode turns a buffered upstream success body back into the client dialect;
// stream wraps the SSE equivalent.
type translationPath struct {
	client backend.Kind // inbound API the client spoke
	kind   backend.Kind // wire format produced for the backend
	encode func(env translateEnv) ([]byte, error)
	decode func(env translateEnv, data []byte) ([]byte, error)
	stream func(env translateEnv, client io.Writer, flush func()) streamTranslator
}

// translations is every off-diagonal conversion; diagonal entries are
// passthrough (the body is forwarded with only the model rewritten).
var translations = indexTranslations(
	// Anthropic clients on OpenAI-shaped backends.
	anthropicClientPath(backend.KindOpenAIChat, translate.ToOpenAI, translate.FromOpenAI, translate.NewStreamWriter),
	anthropicClientPath(backend.KindOpenAIResponses, translate.ToResponses, translate.FromResponses, translate.NewResponsesStreamWriter),

	// Chat-completions clients.
	chatClientPath(backend.KindOpenAIResponses, translate.ChatToResponses, translate.ChatFromResponses, translate.ChatStreamFromResponses),
	chatClientPath(backend.KindAnthropic, translate.ChatToAnthropic, translate.ChatFromAnthropic, translate.NewChatStreamFromAnthropic),

	// Responses clients.
	responsesClientPath(backend.KindOpenAIChat, translate.ResponsesToChat, translate.ResponsesFromChatForRequest, translate.NewResponsesStreamFromChatForRequest),
	responsesClientPath(backend.KindAnthropic, translate.ResponsesToAnthropic, translate.ResponsesFromAnthropicForRequest, translate.NewResponsesStreamFromAnthropicForRequest),
)

// indexTranslations keys each path by its [inbound, wire] pair.
func indexTranslations(paths ...*translationPath) map[[2]backend.Kind]*translationPath {
	index := make(map[[2]backend.Kind]*translationPath, len(paths))
	for _, path := range paths {
		index[[2]backend.Kind{path.client, path.kind}] = path
	}
	return index
}

// anthropicClientPath serves Messages clients. The request is parsed once into
// the shared translate.Request. Unsigned OpenAI reasoning is always suppressed
// on Messages output (includeThinking=false), even when the client requested
// thinking: it cannot become a signed thinking block, and dropping it beats
// failing the whole turn.
func anthropicClientPath[S streamTranslator](
	wire backend.Kind,
	encode func(request *translate.Request, model string) ([]byte, error),
	decode func(data []byte, clientModel string, includeThinking bool) ([]byte, error),
	stream func(client io.Writer, flush func(), clientModel string, includeThinking bool) S,
) *translationPath {
	return &translationPath{
		client: backend.KindAnthropic,
		kind:   wire,
		encode: func(env translateEnv) ([]byte, error) {
			return encode(env.anthropic, env.model)
		},
		decode: func(env translateEnv, data []byte) ([]byte, error) {
			return decode(data, env.clientModel, false)
		},
		stream: func(env translateEnv, client io.Writer, flush func()) streamTranslator {
			return stream(client, flush, env.clientModel, false)
		},
	}
}

// chatClientPath serves Chat Completions clients; converting back needs only
// the client-facing model name.
func chatClientPath[S streamTranslator](
	wire backend.Kind,
	encode func(body []byte, model string) ([]byte, error),
	decode func(data []byte, clientModel string) ([]byte, error),
	stream func(client io.Writer, flush func(), clientModel string) S,
) *translationPath {
	return &translationPath{
		client: backend.KindOpenAIChat,
		kind:   wire,
		encode: func(env translateEnv) ([]byte, error) { return encode(env.body, env.model) },
		decode: func(env translateEnv, data []byte) ([]byte, error) {
			return decode(data, env.clientModel)
		},
		stream: func(env translateEnv, client io.Writer, flush func()) streamTranslator {
			return stream(client, flush, env.clientModel)
		},
	}
}

// responsesClientPath serves Responses clients; converting back also reads the
// original request, whose fields the Responses output echoes.
func responsesClientPath[S streamTranslator](
	wire backend.Kind,
	encode func(body []byte, model string) ([]byte, error),
	decode func(data []byte, clientModel string, request []byte) ([]byte, error),
	stream func(client io.Writer, flush func(), clientModel string, request []byte) S,
) *translationPath {
	return &translationPath{
		client: backend.KindOpenAIResponses,
		kind:   wire,
		encode: func(env translateEnv) ([]byte, error) { return encode(env.body, env.model) },
		decode: func(env translateEnv, data []byte) ([]byte, error) {
			return decode(data, env.clientModel, env.body)
		},
		stream: func(env translateEnv, client io.Writer, flush func()) streamTranslator {
			return stream(client, flush, env.clientModel, env.body)
		},
	}
}

// wirePreference lists the wire formats each inbound API prefers, most
// natural first: natively before translated, OpenAI shapes before Anthropic
// for OpenAI clients.
var wirePreference = map[backend.Kind][]backend.Kind{
	backend.KindAnthropic:       {backend.KindAnthropic, backend.KindOpenAIChat, backend.KindOpenAIResponses},
	backend.KindOpenAIChat:      {backend.KindOpenAIChat, backend.KindOpenAIResponses, backend.KindAnthropic},
	backend.KindOpenAIResponses: {backend.KindOpenAIResponses, backend.KindOpenAIChat, backend.KindAnthropic},
}

// resolvedWire is the chosen way to reach a backend from one inbound API:
// native passthrough, or a conversion path.
type resolvedWire struct {
	native bool             // forward the inbound body unchanged (model rewrite only)
	path   *translationPath // conversion to apply when not native
}

// kind is the wire format actually sent upstream for an inbound API.
func (w resolvedWire) kind(inbound backend.Kind) backend.Kind {
	if !w.native && w.path != nil {
		return w.path.kind
	}
	return inbound
}

// resolveWire picks the first wire format the backend supports under the
// inbound API's preference order. ok=false means the backend serves neither
// this API nor anything translatable. When the backend implements
// ModelWireOverrider, native support is decided per model so a provider can
// force translation for models whose native endpoint is unreliable.
func resolveWire(in backend.Kind, b backend.Backend, model string) (resolvedWire, bool) {
	supports := b.Supports
	if mo, ok := b.(backend.ModelWireOverrider); ok {
		supports = func(kind backend.Kind) bool { return mo.SupportsModel(kind, model) }
	}
	for _, want := range wirePreference[in] {
		if !supports(want) {
			continue
		}
		if want == in {
			return resolvedWire{native: true}, true
		}
		return resolvedWire{path: translations[[2]backend.Kind{in, want}]}, true
	}
	return resolvedWire{}, false
}

// applyCodexReasoningEffort adds the selector's effort to a Responses request.
// It runs after translation so native and translated requests receive it.
func applyCodexReasoningEffort(rt route, wire resolvedWire, payload []byte, effort string) ([]byte, error) {
	if effort == "" || rt.backend.Name() != "codex" {
		return payload, nil
	}
	wireKind := backend.KindOpenAIResponses
	if !wire.native && wire.path != nil {
		wireKind = wire.path.kind
	}
	if wireKind != backend.KindOpenAIResponses {
		return payload, nil
	}
	var request map[string]any
	if err := json.Unmarshal(payload, &request); err != nil {
		return nil, fmt.Errorf("request body is not valid JSON: %v", err)
	}
	if reasoning, exists := request["reasoning"]; exists && reasoning != nil {
		if _, ok := reasoning.(map[string]any); !ok {
			return nil, errors.New("reasoning must be a JSON object")
		}
	} else {
		request["reasoning"] = map[string]any{}
	}
	reasoning := request["reasoning"].(map[string]any)
	reasoning["effort"] = effort
	return json.Marshal(request)
}

// outputTokenFields names each wire's cap on generated tokens.
var outputTokenFields = []string{"max_tokens", "max_completion_tokens", "max_output_tokens"}

// clampOutputTokens lowers the request's output cap to the model's declared
// maximum (operator model_metadata, else the backend's live catalog). A cap
// is an upper bound the model can never exceed anyway, while gateways such as
// Open Design reject a larger one outright with an opaque 400 — and clients
// like Claude Code size it from their own guess about an unknown model. An
// Anthropic request whose thinking budget would no longer fit is left as is.
func (s *Server) clampOutputTokens(log logrus.FieldLogger, rt route, wireKind backend.Kind, payload []byte) []byte {
	limit := s.modelMetadata(rt.backend, rt.model).MaxOutputTokens
	if limit == nil || *limit <= 0 {
		return payload
	}
	if wireKind == backend.KindAnthropic {
		var probe struct {
			Thinking struct {
				BudgetTokens int64 `json:"budget_tokens"`
			} `json:"thinking"`
		}
		if json.Unmarshal(payload, &probe) == nil && probe.Thinking.BudgetTokens >= int64(*limit) {
			return payload
		}
	}
	clamped, changed := clampTopLevelInts(payload, outputTokenFields, int64(*limit))
	if changed {
		log.WithField("max_output_tokens", *limit).Debug("clamped the request's output cap to the model maximum")
	}
	return clamped
}
