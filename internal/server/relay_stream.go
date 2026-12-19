package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/denysvitali/llm-proxy/internal/backend"
	"github.com/denysvitali/llm-proxy/internal/shape"
	"github.com/denysvitali/llm-proxy/internal/sse"
	"github.com/denysvitali/llm-proxy/internal/translate"
)

// midstreamFailureMessage is the client-facing message for an upstream stream
// that broke after content had already been forwarded.
const midstreamFailureMessage = "the upstream stream was interrupted mid-response"

// streamDoneChecker recognizes terminal payloads only after a complete SSE
// frame has been decoded. Event headers cannot turn arbitrary data into success.
func streamDoneChecker(format backend.Kind) func(sse.Event) bool {
	return func(event sse.Event) bool {
		if format == backend.KindOpenAIChat {
			return bytes.Equal(event.Data, []byte("[DONE]"))
		}
		var payload struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(event.Data, &payload) != nil || (event.Type != "" && event.Type != payload.Type) {
			return false
		}
		switch format {
		case backend.KindAnthropic:
			return payload.Type == "message_stop" || payload.Type == "error"
		case backend.KindOpenAIResponses:
			switch payload.Type {
			case "response.completed", "response.incomplete", "response.failed", "error":
				return true
			}
		}
		return false
	}
}

// gatedWriterState is the commitment lifecycle of a gatedWriter:
//
//	uncommitted --first non-empty Write--> committed (headers sent)
//	committed   --write error-->           failed    (error is sticky)
//
// failed is terminal: every later Write returns the recorded error.
type gatedWriterState int

const (
	gateUncommitted gatedWriterState = iota
	gateCommitted
	gateFailed
)

func (st gatedWriterState) String() string {
	switch st {
	case gateUncommitted:
		return "uncommitted"
	case gateCommitted:
		return "committed"
	case gateFailed:
		return "failed"
	default:
		return "unknown"
	}
}

// gatedWriter commits the response headers the moment the first byte of
// streamed output flows, so a failure before that point can still be answered
// with a clean non-2xx error.
type gatedWriter struct {
	open  func() io.Writer
	w     io.Writer
	tap   *shape.Tap
	state gatedWriterState
	err   error
}

// committed reports whether response headers have reached the client.
func (g *gatedWriter) committed() bool { return g.state != gateUncommitted }

// failed reports whether a client write has failed; err holds the cause.
func (g *gatedWriter) failed() bool { return g.state == gateFailed }

// commit opens the client response; only an uncommitted gate can commit.
func (g *gatedWriter) commit() {
	if g.state != gateUncommitted {
		return
	}
	g.w = g.open()
	g.state = gateCommitted
}

// fail records a client write error; only a committed gate can fail.
func (g *gatedWriter) fail(err error) {
	if g.state != gateCommitted {
		return
	}
	g.err = err
	g.state = gateFailed
}

func (g *gatedWriter) Write(payload []byte) (int, error) {
	if g.failed() {
		return 0, g.err
	}
	if len(payload) == 0 {
		return 0, nil
	}
	g.commit()
	if g.tap != nil {
		_, _ = g.tap.Write(payload)
	}
	n, err := g.w.Write(payload)
	if err == nil && n < len(payload) {
		err = io.ErrShortWrite
	}
	if err != nil {
		g.fail(err)
	}
	return n, err
}

// streamGate captures only the writer and response metadata needed to
// commit headers. An early flush leaves the gate open for retries.
func streamGate(w http.ResponseWriter, resp *backend.Response, native bool) (*gatedWriter, func()) {
	gate := &gatedWriter{open: func() io.Writer {
		if native {
			commitNative(w, resp, "text/event-stream")
		} else {
			header := w.Header()
			header.Set("Content-Type", "text/event-stream")
			header.Set("Cache-Control", "no-cache")
			header.Set("X-Accel-Buffering", "no")
			w.WriteHeader(http.StatusOK)
		}
		return w
	}}
	var flush func()
	if flusher, ok := w.(http.Flusher); ok {
		flush = func() {
			if gate.committed() {
				flusher.Flush()
			}
		}
	}

	return gate, flush
}

func (r *responseRelay) stream(resp *backend.Response) (exchangeResult, error) {
	gate, flush := streamGate(r.w, resp, r.wire.native)
	var writer streamTranslator
	var err error
	if r.wire.native {
		_, complete, readErr := sse.Relay(gate, flush, resp.Body, streamDoneChecker(r.env.kind))
		if !complete {
			err = readErr
		}
	} else {
		gate.tap = shape.NewTap()
		writer = r.wire.path.stream(r.env, gate, flush)
		err = writer.Consume(resp.Body)
		if err == nil {
			r.tr.noteClientResponse(gate.tap.Body())
		}
	}

	switch {
	case gate.failed():
		return deliveryFailure(true, gate.err.Error()), nil
	case !gate.committed():
		if err == nil {
			err = errors.New("upstream ended the stream without emitting any events")
		}
		return exchangeResult{}, err
	case err == nil:
		return servedExchange(true), nil
	default:
		r.surfaceFailure(writer, err)
		return surfacedExchange(), nil
	}
}

// A partial stream can't be replayed. Native replies use the client
// dialect, translated ones use the writer that owns the stream state.
func (r *responseRelay) surfaceFailure(writer streamTranslator, err error) {
	r.log.WithError(err).Warn("upstream stream broke after content was forwarded; surfacing an in-stream error")
	if r.wire.native {
		r.dialect.surfaceStream(r.w, midstreamFailureMessage)
		return
	}
	message := midstreamFailureMessage
	var upstream *translate.UpstreamError
	if errors.As(err, &upstream) {
		message = upstream.Message
	}
	writer.Fail(message)
}
