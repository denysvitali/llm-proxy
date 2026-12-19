package server

// Body sniffing: a bounded copy of each upstream body, folded into the
// attempt's tracker once the body is done.

import (
	"bytes"
	"encoding/json"
	"io"
	"strconv"
	"strings"

	"github.com/denysvitali/llm-proxy/internal/backend"
	"github.com/denysvitali/llm-proxy/internal/shape"
	"github.com/denysvitali/llm-proxy/internal/sse"
	"github.com/denysvitali/llm-proxy/internal/stats"
	"github.com/denysvitali/llm-proxy/internal/translate"
)

// sniffCap bounds how much of an upstream body is retained for parsing. The
// client always receives every byte; past the cap only the parsing copy
// stops growing (usage stats are lost for that response).
const sniffCap = 8 << 20

// sniffBufState is the parsing copy's lifecycle. Forwarding is unaffected:
// the client receives every byte in either state.
//
//	state           event                          next state
//	sniffBuffering  Read, copy stays <= sniffCap   sniffBuffering  (bytes retained)
//	sniffBuffering  Read, copy would exceed cap    sniffOverflowed (copy discarded)
//	sniffOverflowed Read                           sniffOverflowed (nothing retained)
//
// Close is a separate idempotent latch (closed): open → closed on the first
// Close, later Closes are no-ops.
type sniffBufState uint8

const (
	sniffBuffering sniffBufState = iota
	sniffOverflowed
)

func (s sniffBufState) String() string {
	switch s {
	case sniffBuffering:
		return "buffering"
	case sniffOverflowed:
		return "overflowed"
	}
	return "sniffBufState(" + strconv.Itoa(int(s)) + ")"
}

// sniffVerdict classifies a finished attempt body; Finish applies one rule
// per verdict.
//
//	retained body  attempt status  wire  verdict
//	empty          any             any   sniffNoBody      (nothing to fold)
//	non-empty      non-2xx/error   any   sniffFailed      (body message → errMsg)
//	non-empty      2xx             SSE   sniffStream      (scan for failure events)
//	non-empty      2xx             JSON  sniffErrorBody   (error object: mark failure)
//	non-empty      2xx             JSON  sniffOK          (otherwise)
type sniffVerdict uint8

const (
	sniffNoBody sniffVerdict = iota
	sniffFailed
	sniffStream
	sniffErrorBody
	sniffOK
)

func (v sniffVerdict) String() string {
	switch v {
	case sniffNoBody:
		return "no-body"
	case sniffFailed:
		return "failed"
	case sniffStream:
		return "stream"
	case sniffErrorBody:
		return "error-body"
	case sniffOK:
		return "ok"
	}
	return "sniffVerdict(" + strconv.Itoa(int(v)) + ")"
}

// sniffer forwards upstream bytes verbatim while keeping a bounded copy so
// usage/tool-call stats can be parsed at Finish.
type sniffer struct {
	body          io.ReadCloser
	tracker       *tracker
	sse           bool
	attemptStatus string // HTTP status of the attempt this body belongs to
	buf           bytes.Buffer
	state         sniffBufState
	closed        bool
	// tap records the body's key/type structure as it streams past, under its
	// own bounds and independently of sniffCap, so the shape survives bodies
	// too large for the parsing copy.
	tap *shape.Tap
}

// observeResponse keeps one parsing buffer per in-flight request. Every
// retry settles the prior response before reading a new body.
func (t *tracker) observeResponse(resp *backend.Response, streaming bool) {
	streaming = streaming || strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream")
	t.response = newSniffer(resp.Body, t, streaming, resp.Status)
	resp.Body = t.response
}

// finishResponse folds usage by high-water mark and releases the copy even
// when another retry follows. Close is idempotent for canceled requests.
func (t *tracker) finishResponse() {
	if t.response != nil {
		t.response.Finish()
		_ = t.response.Close()
		t.response = nil
	}
}

// newSniffer wraps one attempt's body. The status is frozen at creation:
// several attempts may share a tracker across retries, and a deferred Finish
// must judge the body it held, not whatever status the tracker carries by
// the time Finish runs.
func newSniffer(body io.ReadCloser, tr *tracker, sse bool, status int) *sniffer {
	attemptStatus := stats.StatusError
	if status > 0 {
		attemptStatus = strconv.Itoa(status)
	}
	return &sniffer{body: body, tracker: tr, sse: sse, attemptStatus: attemptStatus, tap: shape.NewTap()}
}

// retain is the buffering → overflowed transition point: it keeps p while the
// copy fits under sniffCap and otherwise discards the copy for good.
func (sn *sniffer) retain(p []byte) {
	if sn.state != sniffBuffering {
		return
	}
	if int64(sn.buf.Len())+int64(len(p)) > sniffCap {
		sn.state = sniffOverflowed
		sn.buf.Reset()
		return
	}
	sn.buf.Write(p)
}

func (sn *sniffer) Read(p []byte) (int, error) {
	n, err := sn.body.Read(p)
	if n > 0 {
		sn.tracker.noteFirstByte()
		sn.retain(p[:n])
		_, _ = sn.tap.Write(p[:n])
	}
	return n, err
}

// Close passes through; idempotent because relay helpers and forward paths
// may both defer it.
func (sn *sniffer) Close() error {
	if sn.closed {
		return nil
	}
	sn.closed = true
	return sn.body.Close()
}

// verdict classifies the retained body; see sniffVerdict.
func (sn *sniffer) verdict(data []byte) sniffVerdict {
	switch {
	case len(data) == 0:
		return sniffNoBody
	case sn.attemptStatus == stats.StatusError || !strings.HasPrefix(sn.attemptStatus, "2"):
		return sniffFailed
	case sn.sse:
		return sniffStream
	case errorShapedBody(data) != nil:
		return sniffErrorBody
	}
	return sniffOK
}

// Finish parses whatever was retained and folds it into the tracker. Two
// post-processing rules apply to the retained body:
//
//   - An upstream reply that is not a 2xx records why: its body's error
//     message becomes the tracker's failure summary. Later successful attempts
//     leave earlier messages alone, so a recovered retry keeps the reason of
//     the attempt that failed.
//   - A 2xx reply whose JSON body carries a top-level "error" object (the
//     gateway/quota shape nativeJSON rejects) marks the request as a
//     failure so uptime stays honest.
func (sn *sniffer) Finish() {
	data := sn.buf.Bytes()
	verdict := sn.verdict(data)
	// The tap sees every byte, including bodies past sniffCap, so the shape is
	// recorded even when the parsing copy was discarded.
	sn.tracker.noteUpstreamResponse(sn.tap.Body())
	if verdict == sniffNoBody {
		return
	}
	sn.tracker.rep.MergeMax(stats.ParseUsage(data, sn.sse))
	switch verdict {
	case sniffStream:
		for _, payload := range sseDataPayloads(data) {
			var event struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(payload, &event) == nil && (event.Type == "response.failed" || event.Type == "error") {
				sn.tracker.markBodyFailure()
				sn.tracker.errMsg = stats.TruncateMessage(translate.ResponsesFailure(payload).Error())
			}
		}
	case sniffErrorBody:
		// Gateway-200: the exchange will answer 502 for this. Mark the whole
		// request failed so uptime counts it, and keep the body's message.
		sn.tracker.markBodyFailure()
		if msg := stats.TruncateMessage(upstreamErrorSummary(data)); msg != "" {
			sn.tracker.errMsg = msg
		}
	case sniffFailed:
		if msg := stats.TruncateMessage(upstreamErrorSummary(data)); msg != "" {
			sn.tracker.errMsg = msg
		}
	}
}

// sseDataPayloads returns data from complete frames using the same bounded
// framing rules as translation and native completion detection.
func sseDataPayloads(data []byte) [][]byte {
	var out [][]byte
	_ = sse.Scan(bytes.NewReader(data), func(event sse.Event) (bool, error) {
		out = append(out, append([]byte(nil), event.Data...))
		return false, nil
	})
	return out
}
