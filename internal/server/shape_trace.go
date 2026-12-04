package server

import (
	"time"

	"github.com/denysvitali/llm-proxy/internal/shape"
	"github.com/denysvitali/llm-proxy/internal/stats"
)

// noteClientRequest records the inbound request's shape.
func (t *tracker) noteClientRequest(node *shape.Node) {
	if node != nil {
		t.shapes.RequestClient = node
	}
}

// noteUpstreamRequest records the request shape as forwarded on the selected
// wire format. It is called once per attempt; the last attempt's payload is
// the one that produced the recorded response.
func (t *tracker) noteUpstreamRequest(node *shape.Node) {
	if node != nil {
		t.shapes.RequestUpstream = node
	}
}

// noteUpstreamResponse records the upstream body's shape. The last attempt
// wins: a retried stream restarts from the beginning, so the final body is
// the one that describes what actually happened, and an earlier failed
// attempt's error body must not contaminate it.
func (t *tracker) noteUpstreamResponse(body *shape.Body) {
	if stats.BodyRecorded(body) {
		t.shapes.ResponseUpstream = body
	}
}

// noteClientResponse records what the client actually received. A retried
// stream starts over, so the last recorded body wins rather than merging
// duplicate events.
func (t *tracker) noteClientResponse(body *shape.Body) {
	if stats.BodyRecorded(body) {
		t.shapes.ResponseClient = body
	}
}

// finishShapes computes the per-hop diffs and attaches the trace to the
// inspection record when anything was captured.
func (t *tracker) finishShapes() {
	trace := t.shapes
	if trace.RequestClient != nil && trace.RequestUpstream != nil {
		trace.RequestChanges = shape.Diff(jsonShape(trace.RequestClient), jsonShape(trace.RequestUpstream))
	}
	if t.native && trace.ResponseClient == nil && stats.BodyRecorded(trace.ResponseUpstream) {
		trace.ResponseClient = trace.ResponseUpstream
	}
	if trace.ResponseUpstream != nil && trace.ResponseClient != nil {
		trace.ResponseChanges = shape.Diff(trace.ResponseUpstream, trace.ResponseClient)
	}
	if trace.HasContent() {
		t.request.Shapes = &trace
	}
}

// jsonShape wraps an inferred request node as a JSON body so it can be diffed
// with the same machinery used for responses.
func jsonShape(node *shape.Node) *shape.Body {
	return &shape.Body{Format: "json", Shape: node}
}

// ShapeSummary is one retained attempt's conversion fingerprint: identity
// plus how much the proxy structurally changed on each hop. Full trees are
// available from the detail endpoint.
type ShapeSummary struct {
	ID             string      `json:"id"`
	At             time.Time   `json:"at"`
	ProxyRequestID string      `json:"proxy_request_id,omitempty"`
	Backend        string      `json:"backend"`
	Model          string      `json:"model"`
	Kind           string      `json:"kind,omitempty"`
	ClientKind     string      `json:"client_kind,omitempty"`
	Status         string      `json:"status"`
	Request        DiffSummary `json:"request_changes"`
	Response       DiffSummary `json:"response_changes"`
}

// DiffSummary is a diff report reduced to counts for feed-sized payloads.
type DiffSummary struct {
	Recorded bool `json:"recorded"`
	Changed  bool `json:"changed"`
	Added    int  `json:"added"`
	Removed  int  `json:"removed"`
	Retyped  int  `json:"retyped"`
	Cut      bool `json:"cut,omitempty"`
}

func diffSummary(report *shape.DiffReport) DiffSummary {
	if report == nil {
		return DiffSummary{}
	}
	return DiffSummary{
		Recorded: true,
		Changed:  !report.Identical || len(report.Changes) > 0,
		Added:    report.Added,
		Removed:  report.Removed,
		Retyped:  report.Retyped,
		Cut:      report.Cut,
	}
}

// shapeSummary renders one inspected request's fingerprint.
func shapeSummary(req stats.InspectedRequest) ShapeSummary {
	summary := ShapeSummary{
		ID: req.ID, At: req.At, ProxyRequestID: req.ProxyRequestID,
		Backend: req.Backend, Model: req.Model, Kind: req.Kind, Status: req.Status,
	}
	if req.Shapes != nil {
		summary.ClientKind = req.Shapes.ClientKind
		summary.Request = diffSummary(req.Shapes.RequestChanges)
		summary.Response = diffSummary(req.Shapes.ResponseChanges)
	}
	return summary
}
