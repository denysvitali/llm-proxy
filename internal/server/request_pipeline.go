package server

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/sirupsen/logrus"

	"github.com/denysvitali/llm-proxy/internal/backend"
	"github.com/denysvitali/llm-proxy/internal/stats"
	"github.com/denysvitali/llm-proxy/internal/translate"
)

// handleInference shares request validation and routing across all three
// client APIs. The dialect owns errors and stream framing.
func (s *Server) handleInference(w http.ResponseWriter, r *http.Request, kind backend.Kind, dialect clientDialect) {
	body, ok := s.readBody(w, r)
	if !ok {
		return
	}
	envelope, err := decodeEnvelope(body)
	var last []byte
	if err == nil {
		err = envelope.controls.Validate(string(kind))
	}
	if err == nil && kind != backend.KindOpenAIResponses {
		last, err = lastMessage(envelope.messages)
	}
	var reasoningEffort string
	if err == nil && kind != backend.KindAnthropic {
		_, reasoningEffort, err = normalizeCodexModelSelector(envelope.Model)
	}
	if err != nil {
		dialect.writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	rt, found := s.resolveChain(r.Context(), envelope.Model)
	if !found {
		if kind == backend.KindAnthropic {
			writeAnthropicError(w, http.StatusNotFound, "not_found_error", fmt.Sprintf("model %q has no available backend", envelope.Model))
		} else {
			writeOpenAIModelNotFound(w, envelope.Model)
		}
		return
	}
	if kind == backend.KindAnthropic {
		if n := countErroredToolResults(last); n > 0 {
			s.stats.RecordToolErrors(rt[0].backend.Name(), rt[0].model, int64(n))
		}
	}
	log := s.log.WithFields(logrus.Fields{
		"request_id": RequestID(r.Context()),
		"model":      envelope.Model,
		"backend":    rt[0].backend.Name(),
	})
	env := translateEnv{
		kind:            kind,
		body:            body,
		modelSpan:       envelope.modelSpan,
		clientShape:     envelope.shape,
		clientModel:     envelope.Model,
		streaming:       envelope.Stream,
		reasoningEffort: reasoningEffort,
	}
	s.exchangeChain(w, r, log, rt, dialect, env)
}

// preparedRoute keeps the upstream request and its reverse translation
// together. Each fallback starts from a fresh copy of the client environment.
type preparedRoute struct {
	rt   route
	wire resolvedWire
	env  translateEnv
	req  *backend.Request
}

func (s *Server) prepareRoute(r *http.Request, log logrus.FieldLogger, rt route, env translateEnv) (preparedRoute, error) {
	wire, ok := resolveWire(env.kind, rt.backend, rt.model)
	if !ok {
		err := fmt.Errorf("backend %s does not support the %s API", rt.backend.Name(), kindName(env.kind))
		s.noteRejection(r, rt, env, "", err.Error())
		return preparedRoute{}, err
	}
	env.model = rt.model
	kind := wire.kind(env.kind)
	payload, err := prepareRouteRequest(rt, wire, &env)
	if err == nil {
		payload, err = applyCodexReasoningEffort(rt, wire, payload, env.reasoningEffort)
	}
	if err != nil {
		s.noteRejection(r, rt, env, kind, err.Error())
		return preparedRoute{}, err
	}
	req := &backend.Request{
		Kind:      kind,
		Model:     rt.model,
		RawBody:   s.clampOutputTokens(log, rt, kind, payload),
		Header:    r.Header.Clone(),
		Streaming: env.streaming,
	}
	if bc, ok := s.cfg.BackendByType(rt.backend.Name()); ok {
		req.TracePropagation = bc.TracePropagation
	}
	return preparedRoute{rt: rt, wire: wire, env: env, req: req}, nil
}

// prepareRouteRequest encodes a request for one fallback route. Native
// requests only rewrite the model, preserving provider-specific fields and
// original bytes. Translation adds the inbound protocol's validation and
// response options before using the selected translation path.
func prepareRouteRequest(rt route, wire resolvedWire, env *translateEnv) ([]byte, error) {
	if wire.native {
		rewritten, err := replaceModel(env.body, env.modelSpan, rt.model)
		if err != nil {
			return nil, errors.New("request body is not valid JSON")
		}
		if env.kind == backend.KindAnthropic {
			// No backend runs Anthropic's MCP connector; replayed calls go as text.
			rewritten, env.flattened = translate.FlattenMCPBlocks(rewritten)
		}
		return rewritten, nil
	}
	if env.kind == backend.KindAnthropic {
		var err error
		env.anthropic, err = translate.ParseRequest(env.body)
		if err != nil {
			return nil, fmt.Errorf("invalid Anthropic Messages request: %v", err)
		}
	}
	payload, err := wire.path.encode(*env)
	env.anthropic = nil
	if err != nil {
		if env.kind == backend.KindAnthropic {
			return nil, fmt.Errorf("translating request for backend %s failed: %v", rt.backend.Name(), err)
		}
		return nil, fmt.Errorf("cannot translate request for backend %s: %v", rt.backend.Name(), err)
	}
	return payload, nil
}

// noteRejection records a route the proxy refused before dispatch, with the
// client request's key/type structure so the offending field is visible in
// the inspector. wireKind is empty when no wire could be chosen at all.
func (s *Server) noteRejection(r *http.Request, rt route, env translateEnv, wireKind backend.Kind, message string) {
	trace := &stats.ShapeTrace{ClientKind: string(env.kind), WireKind: string(wireKind)}
	trace.RequestClient = env.clientShape
	s.stats.RecordRejection(stats.Rejection{
		Backend: rt.backend.Name(), Model: rt.model, ProxyRequestID: RequestID(r.Context()),
		Kind: string(wireKind), Message: message, Shapes: trace,
	})
}
