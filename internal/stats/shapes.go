package stats

import "github.com/denysvitali/llm-proxy/internal/shape"

// ShapeTrace is the key/type structure of one upstream attempt on both sides
// of the translation matrix. It answers "what flows where" without retaining
// any value: the request the client sent, the request actually forwarded, the
// response the upstream returned, and the response relayed back — plus the
// structural diff at each hop.
//
// Only keys and JSON types are recorded. Prompts, tool arguments, and
// credentials cannot appear in a trace because inference never keeps a value.
type ShapeTrace struct {
	// ClientKind is the inbound API the client spoke; WireKind is the format
	// actually sent upstream. Together they name both ends of the conversion.
	ClientKind       string            `json:"client_kind,omitempty"`
	WireKind         string            `json:"wire_kind,omitempty"`
	RequestClient    *shape.Node       `json:"request_client,omitempty"`
	RequestUpstream  *shape.Node       `json:"request_upstream,omitempty"`
	RequestChanges   *shape.DiffReport `json:"request_changes,omitempty"`
	ResponseUpstream *shape.Body       `json:"response_upstream,omitempty"`
	ResponseClient   *shape.Body       `json:"response_client,omitempty"`
	ResponseChanges  *shape.DiffReport `json:"response_changes,omitempty"`
}

// HasContent reports whether any side of the trace was recorded. A nil trace
// has none.
func (t *ShapeTrace) HasContent() bool {
	return t != nil && (t.RequestClient != nil || t.RequestUpstream != nil ||
		BodyRecorded(t.ResponseUpstream) || BodyRecorded(t.ResponseClient))
}

// BodyRecorded reports whether a response shape carries a recorded format,
// as opposed to being absent or an empty body.
func BodyRecorded(body *shape.Body) bool {
	return body != nil && body.Format != "" && body.Format != "empty"
}
