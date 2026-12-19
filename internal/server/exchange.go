package server

import (
	"context"
	"net/http"

	"github.com/sirupsen/logrus"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/denysvitali/llm-proxy/internal/backend"
)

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
		plan, err := s.prepareRoute(r, routeLog, rt, env)
		if err != nil {
			if final {
				routeLog.WithError(err).Error("cannot encode request for backend; rejecting request")
				dialect.writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
				return
			}
			routeLog.WithError(err).Error("cannot encode request for backend; trying next fallback")
			continue
		}
		result := s.exchange(r.Context(), w, routeLog, dialect, plan, final)
		if final || !result.canAdvanceChain() || r.Context().Err() != nil {
			return
		}
		s.metrics.noteFallback(rt.backend.Name(), chain[i+1].backend.Name())
		routeLog.WithField("fallback", chain[i+1].backend.Name()).
			Warn("backend failed before any output reached the client; falling back")
	}
}

// exchange executes one route. The result is finalized here so a retry,
// translation, or fallback can't independently write another HTTP error.
func (s *Server) exchange(
	ctx context.Context, w http.ResponseWriter, log logrus.FieldLogger,
	dialect clientDialect, plan preparedRoute, final bool,
) (result exchangeResult) {
	rt := plan.rt
	tr := s.track(rt.backend.Name(), rt.model)
	defer tr.done()

	// One child span per backend attempt, so a fallback chain shows up as
	// siblings under the request span with each backend's outcome.
	spanCtx, span := tracer.Start(ctx, "upstream "+rt.backend.Name(),
		trace.WithAttributes(
			attribute.String("llm_proxy.backend", rt.backend.Name()),
			attribute.String("llm_proxy.model", rt.model),
		))

	defer func() { result.endSpan(span) }()

	tr.inspectExchange(RequestID(spanCtx), plan)
	relay := responseRelay{w: w, log: log, dialect: dialect, wire: plan.wire, env: plan.env, tr: tr}
	fetch := func() (*backend.Response, error) {
		tr.finishResponse()
		resp, err := rt.backend.Send(spanCtx, plan.req)
		if err != nil {
			return nil, err
		}
		tr.observeResponse(resp, plan.env.streaming)
		return resp, nil
	}

	resp, err := s.sendWithRetry(spanCtx, log, rt, fetch)
	if spanCtx.Err() != nil {
		tr.noteTransportError(spanCtx.Err())
		return canceledExchange()
	}
	if err != nil {
		tr.noteTransportError(err)
		log.WithError(err).Warn("backend send failed")
		result = failedExchange("backend request failed")
	} else {
		span.SetAttributes(attribute.Int("http.response.status_code", resp.Status))
		if resp.Status < 200 || resp.Status >= 300 {
			result = relay.rejection(resp, plan.req, final)
		} else {
			tr.setUpstreamStatus(resp.Status)
			result = s.relayWithRetry(spanCtx, rt, resp, fetch, &relay)
		}
	}
	return result.finish(w, dialect, final, spanCtx.Err() != nil)
}
