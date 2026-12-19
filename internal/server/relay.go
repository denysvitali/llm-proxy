package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/sirupsen/logrus"

	"github.com/denysvitali/llm-proxy/internal/backend"
	"github.com/denysvitali/llm-proxy/internal/shape"
	"github.com/denysvitali/llm-proxy/internal/translate"
)

// errorShapedBody reports whether a buffered 200 body is a JSON object with a
// non-null top-level "error" key, returning it as the upstream's own failure.
// The check is deliberately narrow: any other shape — including bodies that
// merely fail to parse — relays verbatim, since only an explicit error object
// is proof enough to override the upstream's status line.
func errorShapedBody(data []byte) error {
	var probe struct {
		Error *translate.UpstreamError `json:"error"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return nil // not JSON; not our call to reject
	}
	if probe.Error == nil || (probe.Error.Message == "" && probe.Error.Type == "") {
		return nil
	}
	return probe.Error
}

// responseRelay delivers one backend's replies. Only an interrupted read
// before commitment returns an error to the body retry loop. All other
// paths return a final exchangeResult, including client delivery failures.
type responseRelay struct {
	w       http.ResponseWriter
	log     logrus.FieldLogger
	dialect clientDialect
	wire    resolvedWire
	env     translateEnv
	tr      *tracker
}

// Commit metadata only for the attempt whose bytes reach the client.
// In particular a discarded Codex turn must not affect later routing.
func commitNative(w http.ResponseWriter, resp *backend.Response, defaultType string) {
	header := w.Header()
	copyCodexResponseHeaders(header, resp.Header)
	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = defaultType
	}
	header.Set("Content-Type", contentType)
	w.WriteHeader(resp.Status)
}

const maxBufferedResponse = 16 << 20

// deliver consumes and closes a single successful response.
func (r *responseRelay) deliver(resp *backend.Response) (exchangeResult, error) {
	defer func() { _ = resp.Body.Close() }()
	if r.env.streaming {
		return r.stream(resp)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBufferedResponse+1))
	if err != nil {
		return exchangeResult{}, err
	}
	if len(data) > maxBufferedResponse {
		// The extra byte detects overflow. Never commit a truncated JSON response.
		const message = "upstream response exceeds the 16 MiB buffer limit"
		r.tr.markBodyFailure()
		r.tr.errMsg = message
		return failedExchange(message), nil
	}
	if r.wire.native {
		return r.nativeJSON(resp, data), nil
	}
	return r.translatedJSON(data), nil
}

func (r *responseRelay) nativeJSON(resp *backend.Response, data []byte) exchangeResult {
	if upstreamErr := errorShapedBody(data); upstreamErr != nil {
		return r.upstreamFailure(upstreamErr)
	}
	commitNative(r.w, resp, "application/json")
	n, err := r.w.Write(data)
	if err == nil && n < len(data) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return deliveryFailure(true, err.Error())
	}
	return servedExchange(true)
}

func (r *responseRelay) translatedJSON(data []byte) exchangeResult {
	out, err := r.wire.path.decode(r.env, data)
	if err != nil {
		var upstreamErr *translate.UpstreamError
		if errors.As(err, &upstreamErr) {
			return r.upstreamFailure(upstreamErr)
		}
		r.log.WithError(err).Warn("translating upstream response failed")
		return failedExchange("upstream returned an unreadable response")
	}
	r.w.Header().Set("Content-Type", "application/json")
	r.w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(r.w).Encode(json.RawMessage(out)); err != nil {
		return deliveryFailure(true, err.Error())
	}
	r.tr.noteClientResponse(shape.FromBytes(out))
	return servedExchange(true)
}

func (r *responseRelay) upstreamFailure(err error) exchangeResult {
	r.log.WithError(err).Warn("upstream answered success with an error body")
	return failedExchange(fmt.Sprintf("upstream returned an error: %v", err))
}

// rejection relays a non-2xx response unless a fallback can handle it.
func (r *responseRelay) rejection(resp *backend.Response, req *backend.Request, final bool) exchangeResult {
	body := captureErrorBody(resp, r.tr)
	if resp.Status >= 500 && !final {
		r.log.WithField("upstream_status", resp.Status).Warn("upstream server error; falling back")
		return failedExchange("upstream server error")
	}
	r.log.WithFields(logrus.Fields{
		"upstream_status":     resp.Status,
		"upstream_error":      r.tr.errMsg,
		"request_fingerprint": requestFingerprint(req.Kind, req.RawBody),
	}).Warn("upstream rejected the request; relaying to client")
	if r.wire.native {
		r.dialect.relayError(r.w, resp, body)
	} else {
		data := relayTranslatedUpstreamError(r.w, r.dialect, resp, body, estimateTokens(req.RawBody))
		r.tr.noteClientResponse(shape.FromBytes(data))
	}
	return relayedRejection(fmt.Sprintf("upstream returned HTTP %d", resp.Status))
}
