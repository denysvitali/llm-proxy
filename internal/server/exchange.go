package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/sirupsen/logrus"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/denysvitali/llm-proxy/internal/backend"
	"github.com/denysvitali/llm-proxy/internal/shape"
	"github.com/denysvitali/llm-proxy/internal/stats"
	"github.com/denysvitali/llm-proxy/internal/translate"
)

// Exchange execution connects routing and wire selection to HTTP delivery.
// Wire definitions supply conversions, client dialects format failures,
// and retry.go owns retrying and relaying upstream response bodies.

// maxTranslatedResponseBody caps how much of an upstream response is buffered
// when it must be translated before being handed to the client.
const maxTranslatedResponseBody = 16 << 20

// passthroughCopyBufferSize is the read size used when relaying an upstream
// body verbatim; each read is flushed, bounding SSE event latency.
const passthroughCopyBufferSize = 32 << 10

// exchangeOutcome describes delivery to the client independently of whether
// the fallback chain can try another backend.
type exchangeOutcome int

const (
	// exchangeOK: the backend served the request to completion.
	exchangeOK exchangeOutcome = iota
	// exchangeFailed: the backend failed, or delivery to the client failed.
	exchangeFailed
	// exchangeSurfaced: content had already flowed when the upstream broke;
	// the failure was surfaced as the client protocol's in-band error and
	// replaying on another backend would duplicate output.
	exchangeSurfaced
	// exchangeRejected: a non-retryable upstream rejection was relayed to the
	// client verbatim (typically a 4xx the fallback would repeat).
	exchangeRejected
	// exchangeCanceled: the client stopped waiting before completion.
	exchangeCanceled
)

// String renders an outcome for span attributes.
func (o exchangeOutcome) String() string {
	switch o {
	case exchangeOK:
		return "ok"
	case exchangeFailed:
		return "failed"
	case exchangeSurfaced:
		return "surfaced"
	case exchangeRejected:
		return "rejected"
	case exchangeCanceled:
		return "canceled"
	default:
		return "unknown"
	}
}

// exchangeResult keeps the delivery verdict, response commitment, and replay
// policy separate. A final 502 is a committed failure, not a successful
// exchange; an uncommitted failure may be handed to another backend. The
// commitment/replay pair is read through stage() and changed only by the
// transitions below.
type exchangeResult struct {
	outcome          exchangeOutcome
	committed        bool
	fallbackEligible bool
	message          string
	rejection        *translate.UpstreamError
}

// exchangeStage is the response-commitment lifecycle of one backend attempt,
// derived from (committed, fallbackEligible):
//
//	handoff   --cancel-->           held       (outcome canceled)
//	handoff   --answerRejection-->  committed  (when a rejection is carried)
//	handoff   --answerFinal-->      committed  (final backend's 502)
//	held      --cancel-->           held
//	held      --answerRejection-->  committed  (relayed 400)
//	committed --cancel-->           committed  (outcome canceled, replay off)
//
// Only handoff lets the fallback chain advance; every other stage ends it.
type exchangeStage int

const (
	// exchangeStageHandoff: nothing reached the client and another backend
	// may replay the request.
	exchangeStageHandoff exchangeStage = iota
	// exchangeStageHeld: nothing reached the client, but replay is not
	// allowed (client gone, or a rejection waiting to be relayed).
	exchangeStageHeld
	// exchangeStageCommitted: a response has been written to the client.
	exchangeStageCommitted
)

func (st exchangeStage) String() string {
	switch st {
	case exchangeStageHandoff:
		return "handoff"
	case exchangeStageHeld:
		return "held"
	case exchangeStageCommitted:
		return "committed"
	default:
		return "unknown"
	}
}

func (r exchangeResult) stage() exchangeStage {
	switch {
	case r.committed:
		return exchangeStageCommitted
	case r.fallbackEligible:
		return exchangeStageHandoff
	default:
		return exchangeStageHeld
	}
}

// canAdvanceChain reports whether the fallback chain may hand the request to
// the next backend.
func (r exchangeResult) canAdvanceChain() bool {
	return r.stage() == exchangeStageHandoff
}

// cancel records that the client stopped waiting. A served exchange keeps its
// verdict; any other outcome becomes canceled and loses replay eligibility.
func (r *exchangeResult) cancel() {
	if r.outcome == exchangeOK {
		return
	}
	r.outcome = exchangeCanceled
	r.fallbackEligible = false
}

// answerRejection relays a carried non-retryable rejection as a 400 while
// nothing has been written yet.
func (r *exchangeResult) answerRejection(w http.ResponseWriter, dialect clientDialect) {
	if r.rejection == nil || r.stage() == exchangeStageCommitted {
		return
	}
	dialect.writeError(w, http.StatusBadRequest, "invalid_request_error", r.rejection.Message)
	r.committed = true
}

// answerFinal writes the last backend's 502 for a failure no fallback can
// take over any more.
func (r *exchangeResult) answerFinal(w http.ResponseWriter, dialect clientDialect) {
	if r.stage() != exchangeStageHandoff {
		return
	}
	dialect.writeError(w, http.StatusBadGateway, "api_error", r.message)
	r.committed = true
	r.fallbackEligible = false
}

// failedExchange is an uncommitted failure another backend may take over.
func failedExchange(message string) exchangeResult {
	return exchangeResult{outcome: exchangeFailed, fallbackEligible: true, message: message}
}

// canceledExchange is an attempt the client abandoned before any response.
func canceledExchange() exchangeResult {
	return exchangeResult{outcome: exchangeCanceled}
}

// servedExchange is a completed exchange; committed reports whether any
// response reached the client.
func servedExchange(committed bool) exchangeResult {
	return exchangeResult{outcome: exchangeOK, committed: committed}
}

// deliveryFailure is a failure that may already have reached the client and
// can never be replayed.
func deliveryFailure(committed bool, message string) exchangeResult {
	return exchangeResult{outcome: exchangeFailed, committed: committed, message: message}
}

// surfacedExchange is a broken stream whose failure was reported in-band.
func surfacedExchange() exchangeResult {
	return exchangeResult{outcome: exchangeSurfaced, committed: true}
}

// relayedRejection is an upstream non-2xx answer already relayed verbatim.
func relayedRejection(message string) exchangeResult {
	return exchangeResult{outcome: exchangeRejected, committed: true, message: message}
}

// exchangeOutcomeName renders an outcome for span attributes.
func exchangeOutcomeName(outcome exchangeOutcome) string {
	return outcome.String()
}

// nocloseReader adapts a bytes.Reader as a response body whose Close is a
// no-op, so captured upstream error bodies can be relayed after the original
// connection was already closed without double-close noise.
type nocloseReader struct{ io.Reader }

func (r *nocloseReader) Close() error { return nil }

// exchangeChain walks a resolved route chain: each backend gets the request
// (encoded per its selected wire format) until one serves it. A backend
// that fails or cannot encode before anything reaches the client hands the
// request to the next fallback; the last backend's failure is written to the
// client exactly as a single-backend proxy would have.
func (s *Server) exchangeChain(
	w http.ResponseWriter,
	r *http.Request,
	log logrus.FieldLogger,
	chain []route,
	dialect clientDialect,
	env translateEnv,
) {
	for i := range chain {
		if r.Context().Err() != nil {
			return
		}
		rt := chain[i]
		final := i == len(chain)-1
		routeLog := log.WithField("backend", rt.backend.Name())
		wire, servable := resolveWire(env.kind, rt.backend, rt.model)
		if !servable {
			s.noteRejection(r, rt, env, "", fmt.Sprintf("backend %s does not support the %s API", rt.backend.Name(), kindName(env.kind)))
			if final {
				routeLog.Error("backend does not support this API; rejecting request")
				dialect.writeError(w, http.StatusBadRequest, "invalid_request_error",
					fmt.Sprintf("backend %s does not support the %s API", rt.backend.Name(), kindName(env.kind)))
				return
			}
			routeLog.Error("backend cannot serve this API; trying next fallback")
			continue
		}
		routeEnv := env
		routeEnv.model = rt.model
		payload, err := prepareRouteRequest(rt, wire, &routeEnv)
		if err == nil {
			payload, err = applyCodexReasoningEffort(rt, wire, payload, routeEnv.reasoningEffort)
		}
		if err == nil {
			payload = s.clampOutputTokens(routeLog, rt, wire.kind(env.kind), payload)
		}
		if err != nil {
			s.noteRejection(r, rt, env, wire.kind(env.kind), err.Error())
			if final {
				routeLog.WithError(err).Error("cannot encode request for backend; rejecting request")
				dialect.writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
				return
			}
			routeLog.WithError(err).Error("cannot encode request for backend; trying next fallback")
			continue
		}
		result := s.exchange(w, r, routeLog, rt, dialect, wire, payload, r.Header.Clone(), routeEnv, final)
		if final || !result.canAdvanceChain() || r.Context().Err() != nil {
			return
		}
		s.metrics.noteFallback(rt.backend.Name(), chain[i+1].backend.Name())
		routeLog.WithField("fallback", chain[i+1].backend.Name()).
			Warn("backend failed before any output reached the client; falling back")
	}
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

// exchange dispatches one prepared request: sends upstream on the chosen
// wire format with transient-failure retries (native requests pass through
// with only the model rewritten), sniffs every upstream body for usage
// stats, and relays success bodies to the client — verbatim when native,
// translated otherwise, streaming or buffered as the client asked. Broken
// upstream bodies retry while nothing has reached the client; once content
// has flowed they surface as the protocol's in-band failure. final marks the
// last backend of a fallback chain: only it may write failure responses,
// earlier ones return an uncommitted, fallback-eligible failure.
func (s *Server) exchange(
	w http.ResponseWriter,
	r *http.Request,
	log logrus.FieldLogger,
	rt route,
	dialect clientDialect,
	wire resolvedWire,
	payload []byte,
	header http.Header,
	env translateEnv,
	final bool,
) (result exchangeResult) {
	tr := s.track(rt.backend.Name(), rt.model)
	defer tr.done()

	// One child span per backend attempt, so a fallback chain shows up as
	// siblings under the request span with each backend's outcome.
	spanCtx, span := tracer.Start(r.Context(), "upstream "+rt.backend.Name(),
		trace.WithAttributes(
			attribute.String("llm_proxy.backend", rt.backend.Name()),
			attribute.String("llm_proxy.model", rt.model),
		))
	defer func() {
		span.SetAttributes(
			attribute.String("llm_proxy.outcome", exchangeOutcomeName(result.outcome)),
			attribute.Bool("llm_proxy.response_committed", result.committed),
			attribute.Bool("llm_proxy.fallback_eligible", result.fallbackEligible),
		)
		// Mark failed attempts so span metrics count per-backend errors even
		// when a fallback later served the request; client cancellation is not
		// a backend failure.
		switch result.outcome {
		case exchangeFailed, exchangeSurfaced, exchangeRejected:
			description := result.message
			if description == "" && result.rejection != nil {
				description = result.rejection.Message
			}
			if description == "" {
				description = exchangeOutcomeName(result.outcome)
			}
			span.SetStatus(codes.Error, description)
		}
		span.End()
	}()
	r = r.WithContext(spanCtx)
	// finish normalises an attempt's result: a client that went away cancels
	// any unfinished outcome; otherwise a carried rejection is answered, and
	// the final backend answers any failure still in handoff.
	finish := func(result exchangeResult) exchangeResult {
		if result.outcome != exchangeOK && r.Context().Err() != nil {
			result.cancel()
			return result
		}
		result.answerRejection(w, dialect)
		if final {
			result.answerFinal(w, dialect)
		}
		return result
	}

	wireFormat := wire.kind(env.kind)
	req := &backend.Request{
		Kind:      wireFormat,
		Model:     rt.model,
		RawBody:   payload,
		Header:    header,
		Streaming: env.streaming,
	}
	if bc, ok := s.cfg.BackendByType(rt.backend.Name()); ok {
		req.TracePropagation = bc.TracePropagation
	}
	// Keep only request metadata in the dashboard history. The request and
	// translated payloads can contain prompts, tool inputs, and credentials;
	// neither should outlive this exchange in proxy-owned state.
	tr.inspect(RequestID(r.Context()), string(wireFormat))
	// Record the key/type structure of both request sides: what the client
	// sent and what this attempt actually forwards. Values never leave here.
	tr.shapes.ClientKind, tr.shapes.WireKind = string(env.kind), string(wireFormat)
	tr.native = wire.native
	tr.noteClientRequest(env.clientShape)
	// Model and output-limit rewrites only replace scalar values of the
	// same type. MCP flattening and reasoning injection can change keys.
	if wire.native && !env.flattened && env.reasoningEffort == "" {
		tr.noteUpstreamRequest(env.clientShape)
	} else {
		tr.noteUpstreamRequest(shape.Infer(payload))
	}
	// Every attempt's body is sniffed against the same tracker: usage fields
	// fold by high-water mark, so a recovered retry keeps its stats and a
	// discarded partial one cannot inflate them. All sniffers close when
	// exchange returns.
	var sniffers []*sniffer
	fetch := func() (*backend.Response, error) {
		resp, err := rt.backend.Send(r.Context(), req)
		if err != nil {
			return nil, err
		}
		sse := env.streaming || strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream")
		sn := newSniffer(resp.Body, tr, sse, resp.Status)
		resp.Body = sn
		sniffers = append(sniffers, sn)
		return resp, nil
	}
	defer func() {
		for _, sn := range sniffers {
			sn.Finish()
			_ = sn.Close()
		}
	}()

	resp, err := s.sendWithRetry(r.Context(), log, rt, fetch)
	if r.Context().Err() != nil {
		tr.noteTransportError(r.Context().Err())
		return canceledExchange()
	}
	if err != nil {
		tr.noteTransportError(err)
		log.WithError(err).Warn("backend send failed")
		return finish(failedExchange("backend request failed"))
	}
	tr.setUpstreamStatus(resp.Status)
	span.SetAttributes(attribute.Int("http.response.status_code", resp.Status))

	if resp.Status < 200 || resp.Status >= 300 {
		// Capture the error body once for the stats feed, then hand the relay
		// a fresh reader over the same bytes — the dialect relays re-read the
		// body to forward it to the client.
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorRelay))
		_ = resp.Body.Close()
		tr.noteUpstreamError(errBody)
		resp.Body = &nocloseReader{Reader: bytes.NewReader(errBody)}
		if resp.Status >= 500 && !final {
			// A server-side failure the client must not see while a fallback
			// remains.
			log.WithField("upstream_status", resp.Status).Warn("upstream server error; falling back")
			return finish(failedExchange("upstream server error"))
		}
		log.WithFields(logrus.Fields{
			"upstream_status":     resp.Status,
			"upstream_error":      tr.errMsg,
			"request_fingerprint": requestFingerprint(wireFormat, payload),
		}).Warn("upstream rejected the request; relaying to client")
		if wire.native {
			dialect.relayError(w, resp)
		} else {
			tr.noteClientResponse(shape.FromBytes(relayTranslatedUpstreamError(w, dialect, resp, errBody, estimateTokens(payload))))
		}
		return relayedRejection(fmt.Sprintf("upstream returned HTTP %d", resp.Status))
	}

	switch {
	case wire.native && env.streaming:
		result = s.relayNativeStreaming(r.Context(), w, log, rt, resp, fetch, streamDoneChecker(wireFormat), dialect.surfaceStream)
	case wire.native:
		result = s.relayNativeBuffered(r.Context(), w, log, rt, resp, fetch)
	case env.streaming:
		result = s.relayTranslatedStreaming(r.Context(), w, log, rt, resp, fetch, env, wire.path.stream, tr)
	default:
		result = s.relayTranslatedBuffered(r.Context(), w, log, rt, resp, fetch, env, wire, tr)
	}
	return finish(result)
}

// relayTranslatedBuffered reads a complete successful upstream body, decodes
// it into the client's dialect, and writes it as one JSON response. It
// reports failures without writing them: exchange owns the final error.
func (s *Server) relayTranslatedBuffered(
	ctx context.Context,
	w http.ResponseWriter,
	log logrus.FieldLogger,
	rt route,
	resp *backend.Response,
	fetch upstreamFetch,
	env translateEnv,
	wire resolvedWire,
	tr *tracker,
) exchangeResult {
	data, err := s.fetchResponseBody(ctx, rt, resp, fetch, maxTranslatedResponseBody)
	if err != nil {
		log.WithError(err).Warn("reading upstream response body failed")
		return failedExchange(fmt.Sprintf("upstream response could not be read: %v", err))
	}
	out, err := wire.path.decode(env, data)
	if err != nil {
		var upstreamErr *translate.UpstreamError
		if errors.As(err, &upstreamErr) {
			log.WithError(err).Warn("upstream answered success with an error body")
			return failedExchange(fmt.Sprintf("upstream returned an error: %v", upstreamErr))
		}
		log.WithError(err).Warn("translating upstream response failed")
		return failedExchange("upstream returned an unreadable response")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(json.RawMessage(out)); err != nil {
		return deliveryFailure(true, err.Error())
	}
	tr.noteClientResponse(shape.FromBytes(out))
	return servedExchange(true)
}
